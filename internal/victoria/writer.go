// Package victoria pushes samples to VictoriaMetrics.
package victoria

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"knutsel.space/p1logger/internal/convert"
)

// Writer batches samples in memory and pushes them to
// /api/v1/import/prometheus. When VictoriaMetrics is unreachable the samples
// stay buffered (up to MaxBuffered lines, oldest dropped first).
type Writer struct {
	URL           string // base URL, e.g. http://127.0.0.1:8428
	FlushInterval time.Duration
	BatchSize     int // flush early when this many lines are buffered
	MaxBuffered   int
	Errorf        func(format string, args ...any) // push failures
	Infof         func(format string, args ...any) // recovery after failures

	// While pushes keep failing, repeat the error at most this often.
	ErrorRepeat time.Duration

	client *http.Client
	mu     sync.Mutex
	buf    []string
	kick   chan struct{}

	stats Stats
}

// Stats are counters about the writer, exported as self-monitoring metrics.
type Stats struct {
	Written  uint64
	Dropped  uint64
	Failures uint64
}

// NewWriter returns a writer with defaults filled in.
func NewWriter(baseURL string) *Writer {
	return &Writer{
		URL:           strings.TrimRight(baseURL, "/"),
		FlushInterval: 10 * time.Second,
		BatchSize:     2000,
		MaxBuffered:   200_000,
		client:        &http.Client{Timeout: 15 * time.Second},
		kick:          make(chan struct{}, 1),
		ErrorRepeat:   5 * time.Minute,
	}
}

// Add appends samples to the buffer.
func (w *Writer) Add(samples []convert.Sample) {
	w.mu.Lock()
	for i := range samples {
		w.buf = append(w.buf, FormatLine(&samples[i]))
	}
	if over := len(w.buf) - w.MaxBuffered; over > 0 {
		w.buf = append(w.buf[:0:0], w.buf[over:]...)
		w.stats.Dropped += uint64(over)
	}
	full := len(w.buf) >= w.BatchSize
	w.mu.Unlock()

	if full {
		select {
		case w.kick <- struct{}{}:
		default:
		}
	}
}

// Stats returns a snapshot of the counters.
func (w *Writer) Stats() Stats {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stats
}

// Run flushes periodically until ctx is canceled, then does a final flush.
func (w *Writer) Run(ctx context.Context) {
	ticker := time.NewTicker(w.FlushInterval)
	defer ticker.Stop()

	var (
		failingSince time.Time // zero while pushes succeed
		lastReported time.Time
		failures     int
	)

	for {
		select {
		case <-ctx.Done():
			final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if err := w.Flush(final); err != nil {
				call(w.Errorf, "final flush failed, %d samples lost: %v", w.buffered(), err)
			}
			cancel()
			return
		case <-ticker.C:
		case <-w.kick:
		}

		err := w.Flush(ctx)
		now := time.Now()
		switch {
		case err != nil && failingSince.IsZero():
			failingSince, lastReported, failures = now, now, 1
			call(w.Errorf, "push to VictoriaMetrics failed (%d samples buffered): %v", w.buffered(), err)
		case err != nil:
			failures++
			if now.Sub(lastReported) >= w.ErrorRepeat {
				lastReported = now
				call(w.Errorf, "push to VictoriaMetrics still failing for %s, %d attempts (%d samples buffered): %v",
					now.Sub(failingSince).Round(time.Second), failures, w.buffered(), err)
			}
		case !failingSince.IsZero():
			call(w.Infof, "push to VictoriaMetrics recovered after %s and %d failed attempts",
				now.Sub(failingSince).Round(time.Second), failures)
			failingSince, failures = time.Time{}, 0
		}
	}
}

// Flush sends everything that is buffered.
func (w *Writer) Flush(ctx context.Context) error {
	w.mu.Lock()
	lines := w.buf
	w.buf = nil
	w.mu.Unlock()

	if len(lines) == 0 {
		return nil
	}

	if err := w.push(ctx, lines); err != nil {
		w.mu.Lock()
		w.stats.Failures++
		// put the lines back in front of anything added meanwhile
		w.buf = append(lines, w.buf...)
		if over := len(w.buf) - w.MaxBuffered; over > 0 {
			w.buf = w.buf[over:]
			w.stats.Dropped += uint64(over)
		}
		w.mu.Unlock()
		return err
	}

	w.mu.Lock()
	w.stats.Written += uint64(len(lines))
	w.mu.Unlock()
	return nil
}

func (w *Writer) push(ctx context.Context, lines []string) error {
	var body bytes.Buffer
	gz := gzip.NewWriter(&body)
	for _, l := range lines {
		_, _ = gz.Write([]byte(l))
		_, _ = gz.Write([]byte{'\n'})
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("compress: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL+"/api/v1/import/prometheus", &body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Content-Encoding", "gzip")

	resp, err := w.client.Do(req)
	if err != nil {
		return fmt.Errorf("post: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("status %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func (w *Writer) buffered() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.buf)
}

func call(f func(string, ...any), format string, args ...any) {
	if f != nil {
		f(format, args...)
	}
}

// FormatLine renders a sample in Prometheus text format with a millisecond
// timestamp: name{a="b"} value ts.
func FormatLine(s *convert.Sample) string {
	var b strings.Builder
	b.WriteString(s.Name)
	if len(s.Labels) > 0 {
		b.WriteByte('{')
		for i, l := range s.Labels {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(l.Name)
			b.WriteString(`="`)
			b.WriteString(escapeLabel(l.Value))
			b.WriteByte('"')
		}
		b.WriteByte('}')
	}
	b.WriteByte(' ')
	b.WriteString(strconv.FormatFloat(s.Value, 'g', -1, 64))
	b.WriteByte(' ')
	b.WriteString(strconv.FormatInt(s.Time.UnixMilli(), 10))
	return b.String()
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func escapeLabel(v string) string { return labelEscaper.Replace(v) }
