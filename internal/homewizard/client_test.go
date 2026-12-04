package homewizard

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"knutsel.space/p1logger/internal/ws"
)

const testSerial = "5c2fafaabbcc"

const exampleMeasurement = `{
   "protocol_version": 50,
   "meter_model": "ISKRA  2M550T-101",
   "unique_id": "4E6576657220476F6E6E61204C657420596F7520446F776E",
   "timestamp": "2024-06-28T14:12:34",
   "tariff": 2,
   "energy_import_kwh": 13779.338,
   "energy_import_t1_kwh": 10830.511,
   "energy_import_t2_kwh": 2948.827,
   "energy_export_kwh": 0,
   "power_w": -543,
   "power_l1_w": -676,
   "power_l2_w": 133,
   "power_l3_w": 0,
   "current_l1_a": -4,
   "voltage_sag_l1_count": 1,
   "any_power_fail_count": 4,
   "external": [
      {"unique_id": "4E65", "type": "gas_meter", "timestamp": "2024-06-28T14:00:00", "value": 2569.646, "unit": "m3"}
   ]
}`

// fakeDevice is a minimal HomeWizard P1 Meter: TLS with a device certificate,
// websocket upgrade, authorization and measurement streaming.
func fakeDevice(t *testing.T, certFile, keyFile string) *httptest.Server {
	const token = "secret"
	t.Helper()

	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ws" || r.Header.Get("Upgrade") != "websocket" {
			http.NotFound(w, r)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()

		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
			"Sec-WebSocket-Accept: "+ws.AcceptKey(r.Header.Get("Sec-WebSocket-Key"))+"\r\n\r\n")

		send := func(op byte, fin bool, payload string) {
			b0 := op
			if fin {
				b0 |= 0x80
			}
			_, _ = conn.Write(append([]byte{b0, byte(len(payload))}, payload...))
		}
		sendLong := func(payload string) {
			hdr := []byte{0x81, 126}
			hdr = binary.BigEndian.AppendUint16(hdr, uint16(len(payload)))
			_, _ = conn.Write(append(hdr, payload...))
		}

		send(0x1, true, `{"type":"authorization_requested","data":{"api_version":"2.0.0"}}`)

		var auth struct{ Type, Data string }
		if err := json.Unmarshal(readClientFrame(t, rw.Reader), &auth); err != nil || auth.Type != "authorization" {
			t.Errorf("bad authorization message: %v %+v", err, auth)
			return
		}
		if auth.Data != token {
			send(0x1, true, `{"type":"error","data":{"message":"user:unauthorized"}}`)
			return
		}
		send(0x1, true, `{"type":"authorized"}`)

		var sub struct{ Type, Data string }
		if err := json.Unmarshal(readClientFrame(t, rw.Reader), &sub); err != nil || sub.Type != "subscribe" || sub.Data != "measurement" {
			t.Errorf("bad subscribe message: %v %+v", err, sub)
			return
		}

		send(0x9, true, "ping")                                          // client must answer with a pong
		if got := readClientFrame(t, rw.Reader); string(got) != "ping" { // pong payload
			t.Errorf("expected pong with ping payload, got %q", got)
		}
		msg := `{"type":"measurement","data":` + exampleMeasurement + `}`
		sendLong(msg)
		// the same message fragmented over two frames
		send(0x1, false, msg[:100])
		sendLong2 := msg[100:]
		hdr := []byte{0x80, 126}
		hdr = binary.BigEndian.AppendUint16(hdr, uint16(len(sendLong2)))
		_, _ = conn.Write(append(hdr, sendLong2...))

		send(0x8, true, "\x03\xe8")
		time.Sleep(50 * time.Millisecond)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func readClientFrame(t *testing.T, r *bufio.Reader) []byte {
	t.Helper()
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Errorf("read client frame: %v", err)
		return nil
	}
	if hdr[1]&0x80 == 0 {
		t.Error("client frame is not masked")
	}
	n := int(hdr[1] & 0x7F)
	if n == 126 {
		var ext [2]byte
		_, _ = io.ReadFull(r, ext[:])
		n = int(binary.BigEndian.Uint16(ext[:]))
	}
	var mask [4]byte
	_, _ = io.ReadFull(r, mask[:])
	p := make([]byte, n)
	_, _ = io.ReadFull(r, p)
	for i := range p {
		p[i] ^= mask[i%4]
	}
	return p
}

func testClient(t *testing.T, srv *httptest.Server, serial, token string) *Client {
	t.Helper()
	cfg, err := NewTLSConfig(TLSOptions{CAFile: "testdata/ca.pem", Serial: serial})
	if err != nil {
		t.Fatal(err)
	}
	return &Client{
		Host:         strings.TrimPrefix(srv.URL, "https://"),
		Token:        token,
		TLS:          cfg,
		StallTimeout: 2 * time.Second,
	}
}

func TestStream(t *testing.T) {
	srv := fakeDevice(t, "testdata/device.pem", "testdata/device.key")
	c := testClient(t, srv, testSerial, "secret")

	var got []Measurement
	err := c.Stream(context.Background(), func(m Measurement) { got = append(got, m) })
	if !errors.Is(err, ws.ErrClosed) {
		t.Fatalf("expected ErrClosed after server close, got %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 measurements, got %d", len(got))
	}
	for _, m := range got {
		if m.Numbers["power_w"] != -543 || m.Strings["meter_model"] != "ISKRA  2M550T-101" || len(m.External) != 1 {
			t.Errorf("unexpected measurement: %+v", m)
		}
	}
}

func TestStreamWrongToken(t *testing.T) {
	srv := fakeDevice(t, "testdata/device.pem", "testdata/device.key")
	err := testClient(t, srv, testSerial, "wrong").Stream(context.Background(), func(Measurement) {})
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
}

func TestTLSRejectsWrongSerial(t *testing.T) {
	srv := fakeDevice(t, "testdata/device.pem", "testdata/device.key")
	err := testClient(t, srv, "aabbccddeeff", "secret").Stream(context.Background(), func(Measurement) {})
	if err == nil || !strings.Contains(err.Error(), "serial mismatch") {
		t.Fatalf("expected serial mismatch, got %v", err)
	}
}

func TestTLSRejectsForeignCA(t *testing.T) {
	// self-signed certificate with a valid-looking common name
	srv := fakeDevice(t, "testdata/other.pem", "testdata/other.key")
	err := testClient(t, srv, "", "secret").Stream(context.Background(), func(Measurement) {})
	if err == nil || !strings.Contains(err.Error(), "not signed by HomeWizard CA") {
		t.Fatalf("expected CA verification failure, got %v", err)
	}
}

func TestStreamStall(t *testing.T) {
	// server that accepts TCP but never speaks
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			time.Sleep(3 * time.Second)
			_ = c.Close()
		}
	}()

	cfg, _ := NewTLSConfig(TLSOptions{CAFile: "testdata/ca.pem"})
	c := &Client{Host: ln.Addr().String(), Token: "x", TLS: cfg}
	start := time.Now()
	if err := c.Stream(context.Background(), func(Measurement) {}); err == nil {
		t.Fatal("expected error")
	}
	if time.Since(start) > 12*time.Second {
		t.Fatal("dial did not time out")
	}
}

func TestEmbeddedCA(t *testing.T) {
	if _, err := NewTLSConfig(TLSOptions{}); err != nil {
		t.Fatalf("embedded HomeWizard CA does not load: %v", err)
	}
}

func TestParseMeasurementSkipsNullsAndNested(t *testing.T) {
	m, err := ParseMeasurement([]byte(`{"power_w": 12.5, "x": null, "y": {"a": 1}, "z": true, "meter_model": "X"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Numbers) != 1 || m.Numbers["power_w"] != 12.5 || m.Strings["meter_model"] != "X" {
		t.Fatalf("unexpected: %+v", m)
	}
}
