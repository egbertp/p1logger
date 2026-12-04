package homewizard

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPair(t *testing.T) {
	cert, err := tls.LoadX509KeyPair("testdata/device.pem", "testdata/device.key")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/user" || r.Header.Get("X-Api-Version") != "2" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		if calls.Add(1) < 3 { // button not pressed yet
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"user:creation-not-enabled"}`))
			return
		}
		_, _ = w.Write([]byte(`{"token":"0123456789ABCDEF0123456789ABCDEF","name":"local/p1logger"}`))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()

	cfg, err := NewTLSConfig(TLSOptions{CAFile: "testdata/ca.pem", Serial: testSerial})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	token, err := Pair(ctx, strings.TrimPrefix(srv.URL, "https://"), "p1logger", cfg, 10*time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "0123456789ABCDEF0123456789ABCDEF" || calls.Load() != 3 {
		t.Fatalf("token=%q calls=%d", token, calls.Load())
	}
}
