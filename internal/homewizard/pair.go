package homewizard

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Pair creates a local API user. The user must press the button on the P1 Meter
// while this runs; the device only accepts the request within 30 seconds of
// the button press. It polls every interval until ctx ends.
func Pair(ctx context.Context, host, name string, tlsCfg *tls.Config, interval time.Duration, logf func(string, ...any)) (string, error) {
	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: tlsCfg, Proxy: nil},
	}

	body, err := json.Marshal(map[string]string{"name": "local/" + name})
	if err != nil {
		return "", fmt.Errorf("encode request: %w", err)
	}

	u := url.URL{Scheme: "https", Host: host, Path: "/api/user"}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		token, done, err := pairOnce(ctx, client, u.String(), body)
		if done {
			return token, err
		}
		if err != nil && logf != nil {
			logf("%v", err)
		}

		select {
		case <-ctx.Done():
			return "", fmt.Errorf("pairing aborted: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func pairOnce(ctx context.Context, client *http.Client, u string, body []byte) (token string, done bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return "", true, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Version", "2")

	resp, err := client.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))

	switch resp.StatusCode {
	case http.StatusOK:
		var r struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(respBody, &r); err != nil || r.Token == "" {
			return "", true, errors.New("device returned no token")
		}
		return r.Token, true, nil
	case http.StatusForbidden:
		// user:creation-not-enabled: button not pressed yet, keep polling
		return "", false, nil
	default:
		return "", true, fmt.Errorf("unexpected response %d: %s", resp.StatusCode, bytes.TrimSpace(respBody))
	}
}
