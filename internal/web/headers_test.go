package web

import (
	"bufio"
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/safego"
)

func TestEveryResponseCarriesTheSecurityHeaders(t *testing.T) {
	s, _ := newServer(t)
	s.Cfg.Role = config.RoleServer
	h := s.Handler()
	// An API answer, the SPA, an unknown API route and a refused host all carry them.
	for _, path := range []string{"/api/overview", "/", "/api/nope"} {
		rec := do(t, h, "GET", path, "")
		got := rec.Header()
		if csp := got.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") ||
			strings.Contains(csp, "unsafe-eval") || strings.Contains(csp, "script-src 'self' 'unsafe") {
			t.Errorf("%s: CSP %q", path, csp)
		}
		if got.Get("X-Frame-Options") != "DENY" || got.Get("X-Content-Type-Options") != "nosniff" || got.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s: headers %v", path, got)
		}
	}
	req := httptest.NewRequest("GET", "http://evil.example/api/overview", nil)
	req.Host = "evil.example"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("refused host: %d %v", rec.Code, rec.Header())
	}
}

func TestHandlerPanicIsAReported500(t *testing.T) {
	var reported atomic.Int32
	safego.SetReporter(func(safego.Report) { reported.Add(1) })
	t.Cleanup(func() { safego.SetReporter(nil) })
	h := recoverHandlers(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom with a secret in it") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"internal error"`) || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if reported.Load() != 1 {
		t.Fatalf("reported %d times", reported.Load())
	}
	// A deliberate abort passes through to net/http.
	defer func() {
		if err, ok := recover().(error); !ok || !errors.Is(err, http.ErrAbortHandler) {
			t.Fatal("ErrAbortHandler was swallowed")
		}
	}()
	recoverHandlers(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })).
		ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil))
}

func TestHealthzIsOnlyOkOrNotOk(t *testing.T) {
	s, _ := newServer(t)
	s.Cfg.Role = config.RoleServer
	s.Version = "v9.9.9-secret"
	rec := do(t, s.Handler(), "GET", HealthPath, "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"status":"ok"}` {
		t.Fatalf("%d %q", rec.Code, rec.Body)
	}
	_ = s.DB.Close()
	rec = do(t, s.Handler(), "GET", HealthPath, "")
	if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != `{"status":"error"}` {
		t.Fatalf("closed db: %d %q", rec.Code, rec.Body)
	}
}

// The server's write timeout (cmd/baton newHTTPServer) must not cut the event stream.
func TestEventStreamOutlivesTheWriteTimeout(t *testing.T) {
	s, _ := newServer(t)
	ts := httptest.NewUnstartedServer(s.Handler())
	ts.Config.WriteTimeout = 300 * time.Millisecond
	ts.Start()
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	time.Sleep(800 * time.Millisecond) // past the write timeout
	if err := events.Record(s.DB, "note", "", "after the timeout"); err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if strings.Contains(sc.Text(), "after the timeout") {
				got <- sc.Text()
				return
			}
		}
		got <- ""
	}()
	select {
	case line := <-got:
		if line == "" {
			t.Fatal("the stream was cut at the write timeout")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no event on the stream")
	}
}

// A panicking alert sender must not take the process down: the alert goroutine recovers it
// and logs that the alert was not sent.
func TestAlertAsyncSurvivesAPanickingSender(t *testing.T) {
	var logs bytes.Buffer
	var mu sync.Mutex
	s := &Server{Alert: func(string, string) error { panic("telegram adapter bug") },
		Log: slog.New(slog.NewTextHandler(writerFunc(func(b []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return logs.Write(b) }), nil))}
	s.alertAsync("title", "body")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := strings.Contains(logs.String(), "alert not sent")
		mu.Unlock()
		if got {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no \"alert not sent\" log line: the goroutine died or hung")
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

// A handler that extends its write deadline still answers after the server's write timeout; one
// that does not is cut. (homeMove and reviewAction call extendWriteDeadline.)
func TestExtendWriteDeadlineLetsALongHandlerAnswer(t *testing.T) {
	slow := func(extend bool) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			if extend {
				extendWriteDeadline(w, 5*time.Second)
			}
			time.Sleep(700 * time.Millisecond) // past the 300 ms write timeout
			_, _ = w.Write([]byte("done"))
		}
	}
	for _, tc := range []struct {
		name   string
		extend bool
		want   bool
	}{{"extended", true, true}, {"plain", false, false}} {
		ts := httptest.NewUnstartedServer(slow(tc.extend))
		ts.Config.WriteTimeout = 300 * time.Millisecond
		ts.Start()
		resp, err := http.Get(ts.URL)
		got := false
		if err == nil {
			b := make([]byte, 4)
			n, _ := resp.Body.Read(b)
			got = string(b[:n]) == "done"
			_ = resp.Body.Close()
		}
		ts.Close()
		if got != tc.want {
			t.Errorf("%s: answered=%v, want %v (err %v)", tc.name, got, tc.want, err)
		}
	}
}
