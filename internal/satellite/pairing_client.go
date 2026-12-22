package satellite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"baton/internal/credentials"
)

// ErrAccessRefused means Cloudflare Access answered instead of Baton (a
// redirect to its login): the service token is missing or wrong.
var ErrAccessRefused = errors.New("cloudflare Access refused the request: store the Access service token first with `baton satellite access`")

// RedeemCode trades a pairing code for a device token at serverURL (POST
// /api/sat/pair). It sends the stored Access service token, no device
// token, and follows no redirect. hc nil = a client with a 30 s timeout.
func RedeemCode(ctx context.Context, hc *http.Client, creds credentials.Store, serverURL, code string) (SatPairResponse, error) {
	var out SatPairResponse
	b, err := json.Marshal(SatPairRequest{Code: code})
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(serverURL, "/")+"/api/sat/pair", bytes.NewReader(b))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if id, err := creds.Get(CredAccessClientID); err == nil {
		req.Header.Set("CF-Access-Client-Id", id)
	}
	if sec, err := creds.Get(CredAccessSecret); err == nil {
		req.Header.Set("CF-Access-Client-Secret", sec)
	}
	c := http.Client{Timeout: 30 * time.Second}
	if hc != nil {
		c = *hc
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return out, fmt.Errorf("server %s unreachable: %w", serverURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return out, fmt.Errorf("server answer cut off: %w", err)
	}
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400, resp.StatusCode == http.StatusForbidden:
		return out, ErrAccessRefused
	case resp.StatusCode != http.StatusOK:
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &e) != nil || e.Error == "" {
			e.Error = http.StatusText(resp.StatusCode)
		}
		return out, &APIError{Status: resp.StatusCode, Msg: e.Error}
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("server answer: %w", err)
	}
	if id, ok := TokenDevice(out.Token); !ok || id != out.DeviceID {
		return SatPairResponse{}, errors.New("server answer has no valid device token")
	}
	return out, nil
}
