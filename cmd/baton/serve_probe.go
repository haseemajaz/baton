package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"baton/internal/dispatch"
)

// engineProbeURL is what the breaker's probe asks: the Anthropic API host answers any request (a
// 404 without a key is fine); a transport error or a 5xx means the engine's side is still down.
// A variable so tests can point it at a local server.
var engineProbeURL = "https://api.anthropic.com/"

// breakerProbe is the cheap health probe that ends a global breaker trip: the runner answers (when
// there is one) and the engine's API answers. It starts no agent and costs nothing.
func breakerProbe(remote func() dispatch.Remote, client *http.Client) func(ctx context.Context) error {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return func(ctx context.Context) error {
		if r := remote(); r != nil {
			cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if _, err := r.Alive(cctx); err != nil {
				return fmt.Errorf("runner: %w", err)
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, engineProbeURL, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("engine API: %w", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 500 {
			return errors.New("engine API: " + resp.Status)
		}
		return nil
	}
}
