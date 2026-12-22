package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"baton/internal/config"
	"baton/internal/credentials"
)

func TestWatchdogTelegramUsesOnlyTheMacsOwnBot(t *testing.T) {
	var mu sync.Mutex
	var paths, bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		paths, bodies = append(paths, r.URL.Path), append(bodies, string(b))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	cfg := config.Default()
	creds := credentials.NewMemory()
	got := func() ([]string, []string) {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...), append([]string(nil), bodies...)
	}
	send := func() error {
		return watchdogTelegram(cfg, creds, srv.URL)("Baton server silent", "No answer for 11 minutes.")
	}

	// No chat, or no token of its own: nothing is sent, and it is not an error (notification only).
	if err := send(); err != nil || len(mustPaths(got)) != 0 {
		t.Fatalf("nothing configured: %v %v", err, mustPaths(got))
	}
	cfg.Satellite.WatchdogTelegramChat = "42"
	if err := send(); err != nil || len(mustPaths(got)) != 0 {
		t.Fatalf("a chat but no watchdog token: %v %v", err, mustPaths(got))
	}
	// The server's token on the Mac is never used for the watchdog, whether or not a watchdog token exists.
	_ = creds.Set("telegram-token", "111:server")
	if err := send(); err != nil || len(mustPaths(got)) != 0 {
		t.Fatalf("the server's token must not be picked up: %v %v", err, mustPaths(got))
	}
	_ = creds.Set("watchdog-telegram-token", "111:server")
	if err := send(); err == nil || !strings.Contains(err.Error(), "server's bot token") || len(mustPaths(got)) != 0 {
		t.Fatalf("the same token as the server's: %v %v", err, mustPaths(got))
	}
	// Its own bot: sent to the configured chat, the token only in the URL.
	_ = creds.Set("watchdog-telegram-token", "222:mac")
	if err := send(); err != nil {
		t.Fatal(err)
	}
	gp, gb := got()
	paths, bodies = gp, gb
	if len(paths) != 1 || paths[0] != "/bot222:mac/sendMessage" || !strings.Contains(bodies[0], `"chat_id":"42"`) || strings.Contains(bodies[0], "222:mac") {
		t.Fatalf("request: %v %v", paths, bodies)
	}
}

func mustPaths(got func() ([]string, []string)) []string { p, _ := got(); return p }
