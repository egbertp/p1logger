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
	Logf          func(format string, args ...any)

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

	for {
		select {
		case <-ctx.Done():
			final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if err := w.Flush(final); err != nil {
				w.logf("final flush failed, %d samples lost: %v", w.buffered(), err)
			}
			cancel()
			return
		case <-ticker.C:
		case <-w.kick:
		}

		if err := w.Flush(ctx); err != nil {
			w.logf("push to VictoriaMetrics failed (%d samples buffered): %v", w.buffered(), err)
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

func (w *Writer) logf(format string, args ...any) {
	if w.Logf != nil {
		w.Logf(format, args...)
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
