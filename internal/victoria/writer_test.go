package victoria

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"knutsel.space/p1logger/internal/convert"
)

func sample(v float64) convert.Sample {
	return convert.Sample{
		Name:   "p1_power_watts",
		Labels: []convert.Label{{Name: "meter_model", Value: `Q"x\y`}},
		Value:  v,
		Time:   time.UnixMilli(1719576754123),
	}
}

func TestFormatLine(t *testing.T) {
	s := sample(-543.5)
	got := FormatLine(&s)
	want := `p1_power_watts{meter_model="Q\"x\\y"} -543.5 1719576754123`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestFlushAndRetry(t *testing.T) {
	var (
		mu    sync.Mutex
		lines []string
		fail  atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/import/prometheus" || r.Header.Get("Content-Encoding") != "gzip" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if fail.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		b, _ := io.ReadAll(zr)
		mu.Lock()
		lines = append(lines, strings.Split(strings.TrimSpace(string(b)), "\n")...)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	w := NewWriter(srv.URL + "/")
	w.MaxBuffered = 3

	fail.Store(true)
	w.Add([]convert.Sample{sample(1), sample(2)})
	if err := w.Flush(context.Background()); err == nil {
		t.Fatal("expected error while VictoriaMetrics is down")
	}
	w.Add([]convert.Sample{sample(3), sample(4)}) // buffer now 4 > 3: oldest dropped

	fail.Store(false)
	if err := w.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(lines) != 3 || !strings.Contains(lines[0], "} 2 ") || !strings.Contains(lines[2], "} 4 ") {
		t.Fatalf("unexpected lines: %q", lines)
	}
	st := w.Stats()
	if st.Dropped != 1 || st.Failures != 1 || st.Written != 3 {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

func TestRunFinalFlush(t *testing.T) {
	var got atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		got.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	w := NewWriter(srv.URL)
	w.FlushInterval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()

	w.Add([]convert.Sample{sample(1)})
	cancel()
	<-done
	if got.Load() != 1 {
		t.Fatalf("expected final flush on shutdown, got %d pushes", got.Load())
	}
}

func TestRunReportsFailuresOnce(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	var mu sync.Mutex
	var errs, infos []string
	w := NewWriter(srv.URL)
	w.FlushInterval = 10 * time.Millisecond
	w.Errorf = func(f string, _ ...any) { mu.Lock(); errs = append(errs, f); mu.Unlock() }
	w.Infof = func(f string, _ ...any) { mu.Lock(); infos = append(infos, f); mu.Unlock() }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()

	w.Add([]convert.Sample{sample(1)})
	time.Sleep(150 * time.Millisecond) // ~15 failed pushes
	fail.Store(false)
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(errs) != 1 {
		t.Errorf("expected 1 error line while VictoriaMetrics was down, got %d: %q", len(errs), errs)
	}
	if len(infos) != 1 || !strings.Contains(infos[0], "recovered") {
		t.Errorf("expected one recovery line, got %q", infos)
	}
	if st := w.Stats(); st.Failures < 5 || st.Written != 1 {
		t.Errorf("unexpected stats %+v", st)
	}
}
