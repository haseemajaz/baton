package auth

import (
	"context"
	"encoding/base32"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/web"
)

// stack is the server role's full handler: web.Server with the auth
// middleware as Wrap and the auth routes plus test routes as Routes.
type stack struct {
	c  *clock
	j  *fakeJWKS
	a  *Access
	st *Store
	h  http.Handler
}

func newStack(t *testing.T) *stack {
	t.Helper()
	c := newClock()
	j := newFakeJWKS()
	j.set("k1", &testKey(t, 0).PublicKey)
	a := newAccess(j, c)
	st := newStore(t, c)
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.Server.PublicHost = testHost
	hs := &Handlers{Store: st, Role: config.RoleServer}
	srv := &web.Server{
		DB: st.DB, Cfg: cfg, Port: 7420, Now: c.Now,
		Routes: []func(*http.ServeMux){hs.Register, func(m *http.ServeMux) {
			// GET /healthz comes from web.Server itself in the server role.
			sat := func(w http.ResponseWriter, r *http.Request) {
				id, ok := IdentityFrom(r.Context())
				if !ok || !id.Service {
					http.Error(w, "no service identity in context", 500)
					return
				}
				_, _ = w.Write([]byte(`{"ok":true}`))
			}
			// Reports how the request's session signed in (Identity.LoginMethod).
			m.HandleFunc("GET /api/test/method", func(w http.ResponseWriter, r *http.Request) {
				id, _ := IdentityFrom(r.Context())
				_, _ = w.Write([]byte(id.LoginMethod))
			})
			// Reports whether the session has a passkey assertion from the last five minutes.
			m.HandleFunc("GET /api/test/fresh", func(w http.ResponseWriter, r *http.Request) {
				id, _ := IdentityFrom(r.Context())
				_, _ = w.Write([]byte(strconv.FormatBool(id.PasskeyFresh(c.Now()))))
			})
			m.HandleFunc("POST /api/sat/push", sat)
			m.HandleFunc("GET /api/sat/poll", sat)
		}},
		Wrap: Middleware(a, st, DefaultPublicPaths),
	}
	return &stack{c: c, j: j, a: a, st: st, h: srv.Handler()}
}

func (s *stack) userToken(t *testing.T) string {
	return signJWT(t, testKey(t, 0), "k1", "RS256", userClaims(s.c.Now()))
}

func (s *stack) serviceToken(t *testing.T) string {
	return signJWT(t, testKey(t, 0), "k1", "RS256", serviceClaims(s.c.Now()))
}

// code returns the 6-digit TOTP code for secret at now+d.
func (s *stack) code(secret string, d time.Duration) string {
	raw, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	return totpAt(raw, s.c.Now().Add(d), 6)
}

// do sends a request as the browser on the public host would.
func (s *stack) do(t *testing.T, method, target, body, token, session string) *httptest.ResponseRecorder {
	t.Helper()
	return s.doHost(t, testHost, method, target, body, token, session)
}

func (s *stack) doHost(t *testing.T, host, method, target, body, token, session string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, "http://"+host+target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, "http://"+host+target, nil)
	}
	r.Host = host
	if method != "GET" && method != "HEAD" {
		r.Header.Set("Origin", "https://"+host)
	}
	if token != "" {
		r.Header.Set(AccessHeader, token)
	}
	if session != "" {
		r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: session})
	}
	// Bounded, so a regression that lets a request reach a stream (SSE)
	// fails the test instead of hanging it.
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, r.WithContext(ctx))
	return rec
}

// login opens a Baton session via TOTP and returns the cookie value.
func (s *stack) login(t *testing.T) string {
	t.Helper()
	secret, err := s.st.TOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	s.c.Advance(30 * time.Second) // a fresh TOTP step for each login
	rec := s.do(t, "POST", "/auth/totp", `{"code":"`+s.code(secret, 0)+`"}`, s.userToken(t), "")
	if rec.Code != 200 {
		t.Fatalf("login %d %s", rec.Code, rec.Body)
	}
	ck, err := http.ParseSetCookie(rec.Header().Get("Set-Cookie"))
	if err != nil {
		t.Fatal(err)
	}
	return ck.Value
}

type route struct{ method, path, body string }

// browserRoutes covers the UI, the API, the auth endpoints and unknown paths.
var browserRoutes = []route{
	{"GET", "/", ""},
	{"GET", "/login", ""},
	{"GET", "/assets/index.js", ""},
	{"GET", "/favicon.svg", ""},
	{"GET", "/api/overview", ""},
	{"GET", "/api/events", ""},
	{"GET", "/api/x", ""},
	{"POST", "/api/items", `{}`},
	{"GET", "/auth/me", ""},
	{"POST", "/auth/totp", `{"code":"000000"}`},
	{"POST", "/auth/recovery", `{"code":"x"}`},
	{"POST", "/auth/passkey/begin", `{}`},
	{"POST", "/auth/logout", `{}`},
	{"GET", "/auth/enroll/abc", ""},
	{"GET", "/healthz/", ""},
	{"GET", "/healthzx", ""},
	{"GET", "/nope", ""},
}

var satRoutes = []route{
	{"POST", "/api/sat/push", `{}`},
	{"GET", "/api/sat/poll", ""},
}

func TestAccessRequiredEverywhere(t *testing.T) {
	s := newStack(t)
	session := s.login(t)
	now := s.c.Now()
	sign := func(key int, f func(m map[string]any)) string {
		m := userClaims(now)
		f(m)
		return signJWT(t, testKey(t, key), "k1", "RS256", m)
	}
	bad := []struct{ name, token string }{
		{"no header", ""},
		{"bad signature", sign(1, func(map[string]any) {})},
		{"wrong aud", sign(0, func(m map[string]any) { m["aud"] = []string{"other"} })},
		{"expired", sign(0, func(m map[string]any) { m["exp"] = now.Add(-time.Hour).Unix() })},
		{"wrong email", sign(0, func(m map[string]any) { m["email"] = "eve@example.com" })},
	}
	all := append(append([]route(nil), browserRoutes...), satRoutes...)
	for _, b := range bad {
		for _, rt := range all {
			for _, host := range []string{testHost, "127.0.0.1:7420"} {
				// A valid Baton session never substitutes for Access.
				rec := s.doHost(t, host, rt.method, rt.path, rt.body, b.token, session)
				if rec.Code != http.StatusForbidden {
					t.Errorf("%s %s %s via %s: %d, want 403", b.name, rt.method, rt.path, host, rec.Code)
				}
			}
		}
	}
	// Forged identity headers without the JWT are ignored.
	r := httptest.NewRequest("GET", "http://"+testHost+"/api/overview", nil)
	r.Header.Set("Cf-Access-Authenticated-User-Email", testEmail)
	r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: session})
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Errorf("forged email header: %d, want 403", rec.Code)
	}
	// A service token on any browser route is refused.
	for _, rt := range browserRoutes {
		if rec := s.do(t, rt.method, rt.path, rt.body, s.serviceToken(t), session); rec.Code != http.StatusForbidden {
			t.Errorf("service token on %s %s: %d, want 403", rt.method, rt.path, rec.Code)
		}
	}
	// /healthz needs nothing.
	for _, host := range []string{testHost, "127.0.0.1:7420"} {
		if rec := s.doHost(t, host, "GET", "/healthz", "", "", ""); rec.Code != 200 {
			t.Errorf("/healthz via %s: %d, want 200", host, rec.Code)
		}
	}
}

func TestBrowserRoutesNeedSession(t *testing.T) {
	s := newStack(t)
	tok := s.userToken(t)
	cases := []struct {
		name, method, path, body, session string
		want                              int
		location                          string
	}{
		{"api without session", "GET", "/api/overview", "", "", 401, ""},
		{"api write without session", "POST", "/api/items", `{}`, "", 401, ""},
		{"unknown api without session", "GET", "/api/x", "", "", 401, ""},
		{"page without session", "GET", "/", "", "", 303, "/login"},
		{"deep page without session", "GET", "/projects", "", "", 303, "/login"},
		{"bogus session", "GET", "/api/overview", "", "bogus", 401, ""},
		{"auth me without session", "GET", "/auth/me", "", "", 200, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := s.do(t, tc.method, tc.path, tc.body, tok, tc.session)
			if rec.Code != tc.want {
				t.Fatalf("%d %s, want %d", rec.Code, rec.Body, tc.want)
			}
			if tc.location != "" && rec.Header().Get("Location") != tc.location {
				t.Fatalf("Location = %q, want %q", rec.Header().Get("Location"), tc.location)
			}
			if tc.want == 401 && !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("401 is not JSON: %q", rec.Header().Get("Content-Type"))
			}
		})
	}
	// Public paths need Access but no session.
	for _, p := range []string{"/login", "/assets/index.js", "/favicon.svg", "/manifest.json", "/icon-192.png"} {
		rec := s.do(t, "GET", p, "", tok, "")
		if rec.Code == 401 || rec.Code == 403 || rec.Code == 303 {
			t.Errorf("public %s: %d", p, rec.Code)
		}
	}
	// With a session the API answers.
	session := s.login(t)
	if rec := s.do(t, "GET", "/api/overview", "", s.userToken(t), session); rec.Code != 200 {
		t.Fatalf("overview with session: %d %s", rec.Code, rec.Body)
	}
	rec := s.do(t, "GET", "/auth/me", "", s.userToken(t), session)
	var me struct {
		Role string `json:"role"`
		User *struct {
			Email string `json:"email"`
		} `json:"user"`
		TOTP bool `json:"totp"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || me.User == nil || me.User.Email != testEmail || !me.TOTP || me.Role != "server" {
		t.Fatalf("me = %s (%v)", rec.Body, err)
	}
}

func TestServiceTokenOnlyOnSat(t *testing.T) {
	s := newStack(t)
	session := s.login(t)
	svc := s.serviceToken(t)
	for _, rt := range satRoutes {
		if rec := s.do(t, rt.method, rt.path, rt.body, svc, ""); rec.Code != 200 {
			t.Errorf("service on %s: %d %s, want 200", rt.path, rec.Code, rec.Body)
		}
		// The owner's browser identity, even with a session, is not a satellite.
		if rec := s.do(t, rt.method, rt.path, rt.body, s.userToken(t), session); rec.Code != 403 {
			t.Errorf("email on %s: %d, want 403", rt.path, rec.Code)
		}
	}
	// Path tricks must not carry a service token onto a browser route.
	for _, p := range []string{"/api%2Fsat/push", "/api/sat/../overview", "/api/sat/%2e%2e/overview", "/api/sat/..%2Foverview"} {
		rec := s.do(t, "GET", p, "", svc, "")
		if rec.Code != http.StatusForbidden {
			t.Errorf("service token on %s: %d %s, want 403", p, rec.Code, rec.Body)
		}
	}
}
