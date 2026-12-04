// Package ws is a minimal RFC 6455 websocket client: enough for the HomeWizard
// local API (text messages, ping/pong, close) without third-party modules.
package ws

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // mandated by RFC 6455 for Sec-WebSocket-Accept
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Opcodes from RFC 6455 section 5.2.
const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

const acceptGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// ErrClosed is returned when the server closed the connection.
var ErrClosed = errors.New("websocket closed by peer")

// Conn is a client websocket connection. Reads must happen from one goroutine;
// writes are safe for concurrent use.
type Conn struct {
	nc       net.Conn
	br       *bufio.Reader
	wmu      sync.Mutex
	maxBytes int64
}

// Dial opens a websocket connection. For wss URLs tlsCfg is used for the TLS
// handshake.
func Dial(ctx context.Context, rawURL string, tlsCfg *tls.Config, header http.Header) (*Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse url: %w", err)
	}

	addr := u.Host
	if u.Port() == "" {
		port := "80"
		if u.Scheme == "wss" {
			port = "443"
		}
		addr = net.JoinHostPort(u.Hostname(), port)
	}

	var d net.Dialer
	nc, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}

	if u.Scheme == "wss" {
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if tlsCfg != nil {
			cfg = tlsCfg.Clone()
		}
		if cfg.ServerName == "" && net.ParseIP(u.Hostname()) == nil {
			cfg.ServerName = u.Hostname()
		}
		tc := tls.Client(nc, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = nc.Close()
			return nil, fmt.Errorf("tls: %w", err)
		}
		nc = tc
	}

	c := &Conn{nc: nc, br: bufio.NewReader(nc), maxBytes: 1 << 20}
	if err := c.upgrade(ctx, u, header); err != nil {
		_ = nc.Close()
		return nil, err
	}
	return c, nil
}

func (c *Conn) upgrade(ctx context.Context, u *url.URL, header http.Header) error {
	if dl, ok := ctx.Deadline(); ok {
		_ = c.nc.SetDeadline(dl)
		defer func() { _ = c.nc.SetDeadline(time.Time{}) }()
	}

	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fmt.Errorf("nonce: %w", err)
	}
	key := base64.StdEncoding.EncodeToString(nonce[:])

	req := &http.Request{
		Method:     http.MethodGet,
		URL:        &url.URL{Path: u.Path, RawQuery: u.RawQuery},
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{},
		Host:       u.Host,
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", key)
	req.Header.Set("Sec-WebSocket-Version", "13")

	if err := req.Write(c.nc); err != nil {
		return fmt.Errorf("write handshake: %w", err)
	}

	resp, err := http.ReadResponse(c.br, req)
	if err != nil {
		return fmt.Errorf("read handshake: %w", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusSwitchingProtocols {
		return fmt.Errorf("handshake: unexpected status %s", resp.Status)
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") {
		return errors.New("handshake: missing Upgrade: websocket")
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != AcceptKey(key) {
		return errors.New("handshake: bad Sec-WebSocket-Accept")
	}
	return nil
}

// AcceptKey computes Sec-WebSocket-Accept for a Sec-WebSocket-Key.
func AcceptKey(key string) string {
	h := sha1.Sum([]byte(key + acceptGUID)) //nolint:gosec // RFC 6455
	return base64.StdEncoding.EncodeToString(h[:])
}

// SetReadDeadline sets the deadline for the next ReadMessage.
func (c *Conn) SetReadDeadline(t time.Time) error { return c.nc.SetReadDeadline(t) }

// SetReadLimit caps the size of a single (reassembled) message.
func (c *Conn) SetReadLimit(n int64) { c.maxBytes = n }

// Close closes the underlying connection without a close handshake.
func (c *Conn) Close() error { return c.nc.Close() }

// CloseGracefully sends a close frame and closes the connection.
func (c *Conn) CloseGracefully() error {
	_ = c.writeFrame(opClose, []byte{0x03, 0xE8}, time.Now().Add(time.Second)) // 1000 normal closure
	return c.nc.Close()
}

// WriteText sends one text message.
func (c *Conn) WriteText(data []byte, deadline time.Time) error {
	return c.writeFrame(opText, data, deadline)
}

// ReadMessage returns the next text or binary message, answering pings
// transparently.
func (c *Conn) ReadMessage() ([]byte, error) {
	var msg []byte
	started := false

	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			return nil, err
		}

		switch op {
		case opPing:
			if err := c.writeFrame(opPong, payload, time.Now().Add(5*time.Second)); err != nil {
				return nil, err
			}
			continue
		case opPong:
			continue
		case opClose:
			_ = c.writeFrame(opClose, payload, time.Now().Add(time.Second))
			return nil, ErrClosed
		case opText, opBinary:
			if started {
				return nil, errors.New("protocol error: new message inside fragmented message")
			}
			started = true
			msg = payload
		case opContinuation:
			if !started {
				return nil, errors.New("protocol error: unexpected continuation frame")
			}
			if int64(len(msg)+len(payload)) > c.maxBytes {
				return nil, errors.New("message too large")
			}
			msg = append(msg, payload...)
		default:
			return nil, fmt.Errorf("protocol error: unknown opcode %#x", op)
		}

		if fin {
			return msg, nil
		}
	}
}

func (c *Conn) readFrame() (fin bool, op byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, fmt.Errorf("read frame: %w", err)
	}

	fin = hdr[0]&0x80 != 0
	if hdr[0]&0x70 != 0 {
		return false, 0, nil, errors.New("protocol error: reserved bits set")
	}
	op = hdr[0] & 0x0F
	masked := hdr[1]&0x80 != 0
	n := uint64(hdr[1] & 0x7F)

	switch n {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, fmt.Errorf("read frame: %w", err)
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, fmt.Errorf("read frame: %w", err)
		}
		n = binary.BigEndian.Uint64(ext[:])
	}

	if op >= opClose && (n > 125 || !fin) {
		return false, 0, nil, errors.New("protocol error: invalid control frame")
	}
	if n > uint64(c.maxBytes) { //nolint:gosec // maxBytes is positive
		return false, 0, nil, fmt.Errorf("frame of %d bytes exceeds limit", n)
	}

	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return false, 0, nil, fmt.Errorf("read frame: %w", err)
		}
	}

	payload = make([]byte, n)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return false, 0, nil, fmt.Errorf("read frame: %w", err)
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return fin, op, payload, nil
}

// writeFrame writes one unfragmented, masked frame (clients must mask).
func (c *Conn) writeFrame(op byte, payload []byte, deadline time.Time) error {
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return fmt.Errorf("mask: %w", err)
	}

	frame := make([]byte, 0, 14+len(payload))
	frame = append(frame, 0x80|op)
	switch n := len(payload); {
	case n <= 125:
		frame = append(frame, 0x80|byte(n))
	case n <= 0xFFFF:
		frame = append(frame, 0x80|126)
		frame = binary.BigEndian.AppendUint16(frame, uint16(n))
	default:
		frame = append(frame, 0x80|127)
		frame = binary.BigEndian.AppendUint64(frame, uint64(n))
	}
	frame = append(frame, mask[:]...)
	for i, b := range payload {
		frame = append(frame, b^mask[i%4])
	}

	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.nc.SetWriteDeadline(deadline)
	if _, err := c.nc.Write(frame); err != nil {
		return fmt.Errorf("write frame: %w", err)
	}
	return nil
}
