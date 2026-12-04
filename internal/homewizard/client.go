package homewizard

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"knutsel.space/p1logger/internal/ws"
)

// Message is the envelope used in both directions on /api/ws.
type Message struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data,omitempty"`
}

// ErrUnauthorized is returned when the device rejects the token.
var ErrUnauthorized = errors.New("device rejected the token")

// Client streams measurements from a P1 Meter over the websocket API.
type Client struct {
	Host         string                           // IP address or host name of the P1 Meter
	Token        string                           // local API v2 token
	TLS          *tls.Config                      // from NewTLSConfig
	StallTimeout time.Duration                    // reconnect when no message arrives for this long
	Infof        func(format string, args ...any) // connected
	Warnf        func(format string, args ...any) // skipped or rejected messages
}

// Stream connects, authorizes, subscribes to the measurement topic and calls
// handle for every measurement until ctx is canceled or the connection fails.
// It always returns a non-nil error.
func (c *Client) Stream(ctx context.Context, handle func(Measurement)) error {
	u := url.URL{Scheme: "wss", Host: c.Host, Path: "/api/ws"}

	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, err := ws.Dial(dialCtx, u.String(), c.TLS, http.Header{"X-Api-Version": []string{"2"}})
	cancel()
	if err != nil {
		return fmt.Errorf("connect %s: %w", u.String(), err)
	}
	defer func() { _ = conn.Close() }()

	// Close the connection when the context ends so blocking reads return.
	stop := context.AfterFunc(ctx, func() {
		_ = conn.CloseGracefully()
	})
	defer stop()

	conn.SetReadLimit(1 << 20)

	stall := c.StallTimeout
	if stall <= 0 {
		stall = 30 * time.Second
	}

	if err := c.handshake(conn, stall); err != nil {
		return err
	}

	call(c.Infof, "connected to %s, subscribed to measurement", c.Host)

	for {
		msg, err := readMessage(conn, stall)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}

		switch msg.Type {
		case "measurement":
			m, perr := ParseMeasurement(msg.Data)
			if perr != nil {
				call(c.Warnf, "skipping measurement: %v", perr)
				continue
			}
			handle(m)
		case "error":
			call(c.Warnf, "device error: %s", string(msg.Data))
		}
	}
}

func (c *Client) handshake(conn *ws.Conn, timeout time.Duration) error {
	msg, err := readMessage(conn, timeout)
	if err != nil {
		return fmt.Errorf("waiting for authorization request: %w", err)
	}
	if msg.Type != "authorization_requested" {
		return fmt.Errorf("unexpected first message %q", msg.Type)
	}

	if werr := writeJSON(conn, map[string]any{"type": "authorization", "data": c.Token}); werr != nil {
		return werr
	}

	msg, err = readMessage(conn, timeout)
	if err != nil {
		return fmt.Errorf("waiting for authorization: %w", err)
	}
	switch msg.Type {
	case "authorized":
	case "error":
		return fmt.Errorf("%w: %s", ErrUnauthorized, string(msg.Data))
	default:
		return fmt.Errorf("unexpected authorization response %q", msg.Type)
	}

	return writeJSON(conn, map[string]any{"type": "subscribe", "data": "measurement"})
}

func readMessage(conn *ws.Conn, timeout time.Duration) (Message, error) {
	var msg Message

	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	data, err := conn.ReadMessage()
	if err != nil {
		return msg, fmt.Errorf("read: %w", err)
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&msg); err != nil {
		return msg, fmt.Errorf("decode message: %w", err)
	}

	return msg, nil
}

func writeJSON(conn *ws.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	if err := conn.WriteText(b, time.Now().Add(10*time.Second)); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

func call(f func(string, ...any), format string, args ...any) {
	if f != nil {
		f(format, args...)
	}
}
