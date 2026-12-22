package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestServerRoleGuard(t *testing.T) {
	const host = "baton.example.com"
	cases := []struct {
		name   string
		role   string
		method string
		host   string
		origin string
		want   int
	}{
		{"server GET public host", "server", "GET", host, "", 200},
		{"server write public origin", "server", "POST", host, "https://" + host, 200},
		{"local GET public host", "local", "GET", host, "", 403},
		{"local write public origin", "local", "POST", host, "https://" + host, 403},
		{"server foreign host", "server", "GET", "evil.example.org", "", 403},
		{"server foreign origin", "server", "POST", host, "https://evil.example.org", 403},
		{"server http origin", "server", "POST", host, "http://" + host, 403},
		{"server loopback host stays allowed", "server", "GET", "127.0.0.1:7420", "", 200},
		{"local loopback unchanged", "local", "POST", "127.0.0.1:7420", "http://127.0.0.1:7420", 200},
		{"server loopback origin write", "server", "POST", "127.0.0.1:7420", "http://127.0.0.1:7420", 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newServer(t)
			s.Cfg.Role = tc.role
			s.Cfg.Server.PublicHost = host
			s.Routes = []func(*http.ServeMux){func(m *http.ServeMux) {
				m.HandleFunc("POST /api/extra/ping", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]bool{"ok": true}) })
				m.HandleFunc("GET /api/extra/ping", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]bool{"ok": true}) })
			}}
			req := httptest.NewRequest(tc.method, "http://"+tc.host+"/api/extra/ping", strings.NewReader("{}"))
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.method == "POST" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("%d %s, want %d", rec.Code, rec.Body, tc.want)
			}
		})
	}
}

func TestServerRoleExtensionPoints(t *testing.T) {
	s, _ := newServer(t)
	s.Routes = []func(*http.ServeMux){func(m *http.ServeMux) {
		m.HandleFunc("GET /api/extra/ping", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]bool{"ok": true}) })
	}}
	h := s.Handler()
	if rec := do(t, h, "GET", "/api/extra/ping", ""); rec.Code != 200 {
		t.Fatalf("extra route: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "GET", "/api/x", ""); rec.Code != 404 {
		t.Fatalf("unknown api route: %d", rec.Code)
	}

	// Wrap runs outside guard: it sees (and can answer) a request guard would refuse.
	var order []string
	s.Wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			order = append(order, "wrap")
			if r.URL.Path == "/api/wrapped" {
				w.WriteHeader(http.StatusTeapot)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	h = s.Handler()
	req := httptest.NewRequest("GET", "http://evil.example.org/api/overview", nil)
	req.Host = "evil.example.org"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 || len(order) != 1 {
		t.Fatalf("guard must still refuse after wrap ran: %d order=%v", rec.Code, order)
	}
	req = httptest.NewRequest("GET", "http://evil.example.org/api/wrapped", nil)
	req.Host = "evil.example.org"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusTeapot {
		t.Fatalf("wrap must run before guard: %d", rec.Code)
	}
}

func TestServerRolePublicOriginField(t *testing.T) {
	s, _ := newServer(t)
	s.Cfg.Role = "server"
	s.Cfg.Server.PublicHost = "baton.example.com"
	s.PublicOrigin = "https://alias.example.com"
	for origin, want := range map[string]int{
		"https://baton.example.com": 200,
		"https://alias.example.com": 200,
		"https://other.example.com": 403,
	} {
		req := httptest.NewRequest("POST", "http://baton.example.com/api/dispatch/pause", strings.NewReader("{}"))
		req.Host = "baton.example.com"
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if (want == 403) != (rec.Code == 403) {
			t.Fatalf("origin %s: %d %s, want %d", origin, rec.Code, rec.Body, want)
		}
	}
}
