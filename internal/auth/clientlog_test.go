package auth

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"baton/internal/config"
	"baton/internal/web"
)

// syncBuf is a goroutine-safe log sink.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestFailuresLogTheClient: failed sign-ins, the lockout and requests refused for want of a session name the client
// (the proxy's X-Forwarded-For only when the peer is server.trusted_proxy), so an attack can be traced in the log.
func TestFailuresLogTheClient(t *testing.T) {
	var buf syncBuf
	lg := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c := newClock()
	st := newStore(t, c)
	st.PasskeyOnly = true
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.Server.PublicHost = testHost
	hs := &Handlers{Store: st, Role: config.RoleServer, Identity: config.IdentityPasskey, Log: lg, TrustedProxy: "192.0.2.1"}
	srv := &web.Server{DB: st.DB, Cfg: cfg, Port: 7420, Now: c.Now, Routes: []func(*http.ServeMux){hs.Register},
		Wrap: MiddlewareFor(Gate{Owner: testEmail, TrustedProxy: "192.0.2.1", Log: lg}, st, DefaultPublicPaths)}
	h := srv.Handler()
	send := func(method, target, body string) int {
		r := httptest.NewRequest(method, "http://"+testHost+target, strings.NewReader(body))
		r.Host = testHost
		r.RemoteAddr = "192.0.2.1:5555"
		r.Header.Set("X-Forwarded-For", "198.51.100.7")
		if method != "GET" {
			r.Header.Set("Origin", "https://"+testHost)
			r.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	for i := 0; i < lockFailures; i++ {
		send("POST", "/auth/recovery", `{"code":"AAAA-BBBB-CCCC"}`)
	}
	if code := send("POST", "/auth/passkey/finish", `{"id":"x"}`); code != 401 {
		t.Fatalf("bad passkey: %d", code)
	}
	if code := send("GET", "/api/overview", ""); code != 401 {
		t.Fatalf("no session: %d", code)
	}
	out := buf.String()
	for _, want := range []string{"sign-in failed", "login locked", "no session"} {
		found := false
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, want) && strings.Contains(line, "client=198.51.100.7") {
				found = true
			}
		}
		if !found {
			t.Errorf("no %q line naming the client; log:\n%s", want, out)
		}
	}
	// a scanner on /api/* must not fill the log at the default level
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "no session") && !strings.Contains(line, "level=DEBUG") {
			t.Errorf("no-session line above Debug: %s", line)
		}
	}
	if strings.Contains(out, "AAAA-BBBB-CCCC") {
		t.Fatal("a tried code reached the log")
	}
}
