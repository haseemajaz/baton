package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/web"
)

// newPasskeyStack is the server role without Cloudflare Access (server.identity = "passkey", T-54):
// Baton's own session is the only identity.
func newPasskeyStack(t *testing.T, g Gate) *stack {
	t.Helper()
	c := newClock()
	st := newStore(t, c)
	st.PasskeyOnly = true
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.Server.PublicHost = testHost
	hs := &Handlers{Store: st, Role: config.RoleServer, Identity: config.IdentityPasskey}
	srv := &web.Server{
		DB: st.DB, Cfg: cfg, Port: 7420, Now: c.Now,
		Routes: []func(*http.ServeMux){hs.Register, func(m *http.ServeMux) {
			// Satellite routes rely on the device token (checked by their handlers): no identity is vouched for.
			sat := func(w http.ResponseWriter, r *http.Request) {
				if id, ok := IdentityFrom(r.Context()); ok && (id.Email != "" || id.Service) {
					http.Error(w, "satellite route got an identity", 500)
					return
				}
				_, _ = w.Write([]byte(`{"ok":true}`))
			}
			m.HandleFunc("GET /api/test/method", func(w http.ResponseWriter, r *http.Request) {
				id, _ := IdentityFrom(r.Context())
				_, _ = w.Write([]byte(id.LoginMethod))
			})
			m.HandleFunc("GET /api/test/who", func(w http.ResponseWriter, r *http.Request) {
				id, _ := IdentityFrom(r.Context())
				_, _ = w.Write([]byte(id.Email))
			})
			m.HandleFunc("GET /api/test/fresh", func(w http.ResponseWriter, r *http.Request) {
				id, _ := IdentityFrom(r.Context())
				_, _ = w.Write([]byte(strconv.FormatBool(id.PasskeyFresh(c.Now()))))
			})
			m.HandleFunc("POST /api/sat/push", sat)
			m.HandleFunc("GET /api/sat/poll", sat)
		}},
		Wrap: MiddlewareFor(g, st, DefaultPublicPaths),
	}
	return &stack{c: c, st: st, h: srv.Handler()}
}

func ownerGate() Gate { return Gate{Owner: testEmail} }

func TestPasskeyModeNeedsSession(t *testing.T) {
	s := newPasskeyStack(t, ownerGate())
	pk, err := s.st.NewSessionVia("Safari", MethodPasskey)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := s.st.NewSessionVia("Safari", MethodRecovery)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, method, path, body, session string
		want                              int
		bodyWant, location                string
	}{
		{"api without session", "GET", "/api/overview", "", "", 401, "", ""},
		{"api write without session", "POST", "/api/items", `{}`, "", 401, "", ""},
		{"page without session", "GET", "/", "", "", 303, "", "/login"},
		{"bogus session", "GET", "/api/overview", "", "bogus", 401, "", ""},
		{"me without session", "GET", "/auth/me", "", "", 200, `"user":null`, ""},
		{"api with a passkey session", "GET", "/api/overview", "", pk, 200, "", ""},
		{"who is the owner", "GET", "/api/test/who", "", pk, 200, testEmail, ""},
		{"method is passkey", "GET", "/api/test/method", "", pk, 200, MethodPasskey, ""},
		{"passkey login is fresh", "GET", "/api/test/fresh", "", pk, 200, "true", ""},
		{"recovery session works", "GET", "/api/test/method", "", rc, 200, MethodRecovery, ""},
		{"recovery session is never fresh", "GET", "/api/test/fresh", "", rc, 200, "false", ""},
		{"healthz needs nothing", "GET", "/healthz", "", "", 200, "", ""},
	}
	// Public paths need no session (the files may be missing in this test build: 404 is fine).
	for _, p := range []string{"/login", "/assets/index.js", "/favicon.svg", "/manifest.json", "/icon-192.png"} {
		if rec := s.do(t, "GET", p, "", "", ""); rec.Code == 401 || rec.Code == 403 || rec.Code == 303 {
			t.Errorf("public %s: %d", p, rec.Code)
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := s.do(t, tc.method, tc.path, tc.body, "", tc.session)
			if rec.Code != tc.want {
				t.Fatalf("%d %s, want %d", rec.Code, rec.Body, tc.want)
			}
			if tc.bodyWant != "" && !strings.Contains(rec.Body.String(), tc.bodyWant) {
				t.Fatalf("body %s, want %q", rec.Body, tc.bodyWant)
			}
			if tc.location != "" && rec.Header().Get("Location") != tc.location {
				t.Fatalf("Location = %q, want %q", rec.Header().Get("Location"), tc.location)
			}
		})
	}
}

func TestPasskeyModeSessionEnds(t *testing.T) {
	s := newPasskeyStack(t, ownerGate())
	pk, _ := s.st.NewSessionVia("Safari", MethodPasskey)
	if rec := s.do(t, "GET", "/api/overview", "", "", pk); rec.Code != 200 {
		t.Fatalf("live session: %d", rec.Code)
	}
	s.c.Advance(sessionIdle + time.Minute)
	if rec := s.do(t, "GET", "/api/overview", "", "", pk); rec.Code != 401 {
		t.Fatalf("idle-expired session: %d, want 401", rec.Code)
	}
	pk2, _ := s.st.NewSessionVia("Safari", MethodPasskey)
	if rec := s.do(t, "POST", "/auth/logout-all", `{}`, "", pk2); rec.Code != 200 {
		t.Fatalf("logout-all: %d %s", rec.Code, rec.Body)
	}
	if rec := s.do(t, "GET", "/api/overview", "", "", pk2); rec.Code != 401 {
		t.Fatalf("revoked session: %d, want 401", rec.Code)
	}
}

func TestPasskeyModeRefusesTOTPLogin(t *testing.T) {
	s := newPasskeyStack(t, ownerGate())
	secret, err := s.st.TOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	s.c.Advance(30 * time.Second)
	rec := s.do(t, "POST", "/auth/totp", `{"code":"`+s.code(secret, 0)+`"}`, "", "")
	if rec.Code != http.StatusForbidden || rec.Header().Get("Set-Cookie") != "" {
		t.Fatalf("TOTP login without Access: %d %s cookie=%q, want 403 and no session", rec.Code, rec.Body, rec.Header().Get("Set-Cookie"))
	}
	var me struct {
		Identity  string `json:"identity"`
		TOTPLogin bool   `json:"totp_login"`
	}
	if err := json.Unmarshal(s.do(t, "GET", "/auth/me", "", "", "").Body.Bytes(), &me); err != nil || me.Identity != config.IdentityPasskey || me.TOTPLogin {
		t.Fatalf("me = %+v (%v), want identity passkey and no TOTP login", me, err)
	}
	// A refused TOTP code is not a guess that counts toward the lockout either.
	if _, locked := s.st.Locked(); locked {
		t.Fatal("refused TOTP logins locked sign-in")
	}
}

func TestPasskeyModeStepUpNeedsPasskeySession(t *testing.T) {
	s := newPasskeyStack(t, ownerGate())
	rc, _ := s.st.NewSessionVia("Safari", MethodRecovery)
	rec := s.do(t, "POST", "/auth/stepup/begin", `{}`, "", rc)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "passkey_session_required") {
		t.Fatalf("step-up in a recovery session: %d %s", rec.Code, rec.Body)
	}
	if rec := s.do(t, "POST", "/auth/stepup/begin", `{}`, "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("step-up without session: %d", rec.Code)
	}
}

func TestPasskeyModeWriteGuard(t *testing.T) {
	s := newPasskeyStack(t, ownerGate())
	pk, _ := s.st.NewSessionVia("Safari", MethodPasskey)
	send := func(host, origin, fetchSite, ctype string) int {
		r := httptest.NewRequest("POST", "http://"+host+"/api/items", strings.NewReader(`{}`))
		r.Host = host
		if ctype != "" {
			r.Header.Set("Content-Type", ctype)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if fetchSite != "" {
			r.Header.Set("Sec-Fetch-Site", fetchSite)
		}
		r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: pk})
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		rec := httptest.NewRecorder()
		s.h.ServeHTTP(rec, r.WithContext(ctx))
		return rec.Code
	}
	cases := []struct {
		name, host, origin, site, ctype string
		want                            int
	}{
		{"cross-origin write", testHost, "https://evil.example", "cross-site", "application/json", 403},
		{"http origin of the own host", testHost, "http://" + testHost, "same-origin", "application/json", 403},
		{"browser write without Origin", testHost, "", "same-origin", "application/json", 403},
		{"form post", testHost, "https://" + testHost, "same-origin", "text/plain", 415},
		{"foreign Host header", "evil.example", "https://evil.example", "same-origin", "application/json", 403},
	}
	for _, tc := range cases {
		if got := send(tc.host, tc.origin, tc.site, tc.ctype); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestPasskeyModeSatelliteRoutes(t *testing.T) {
	s := newPasskeyStack(t, ownerGate())
	for _, rt := range satRoutes {
		// No Access service token exists in this mode: the device token (checked by the handlers) is the credential.
		if rec := s.do(t, rt.method, rt.path, rt.body, "", ""); rec.Code != 200 {
			t.Errorf("%s %s: %d %s, want 200", rt.method, rt.path, rec.Code, rec.Body)
		}
	}
	// A session never turns a satellite route into an owner request, and path tricks stay refused.
	pk, _ := s.st.NewSessionVia("Safari", MethodPasskey)
	if rec := s.do(t, "GET", "/api/sat/poll", "", "", pk); rec.Code != 200 {
		t.Errorf("sat with a session: %d %s", rec.Code, rec.Body)
	}
	for _, p := range []string{"/api%2Fsat/push", "/api/sat/../overview", "/api/sat/%2e%2e/overview", "/api/sat/..%2Foverview"} {
		if rec := s.do(t, "GET", p, "", "", ""); rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
			t.Errorf("path trick %s: %d, want 403 or 401", p, rec.Code)
		}
	}
}

func TestPasskeyModeLockoutDoesNotBlockPasskeys(t *testing.T) {
	s := newPasskeyStack(t, ownerGate())
	for i := 0; i < lockFailures; i++ {
		s.do(t, "POST", "/auth/recovery", `{"code":"AAAA-BBBB-CCCC"}`, "", "")
	}
	if _, locked := s.st.Locked(); !locked {
		t.Fatal("recovery codes are not under the lockout")
	}
	if rec := s.do(t, "POST", "/auth/recovery", `{"code":"AAAA-BBBB-CCCC"}`, "", ""); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("recovery while locked: %d, want 429", rec.Code)
	}
	// A stranger guessing recovery codes cannot keep the owner's passkey out.
	if rec := s.do(t, "POST", "/auth/passkey/begin", `{}`, "", ""); rec.Code != 200 {
		t.Fatalf("passkey begin while locked: %d %s, want 200", rec.Code, rec.Body)
	}
}

func TestPasskeyModeFailedPasskeysDoNotCount(t *testing.T) {
	s := newPasskeyStack(t, ownerGate())
	for i := 0; i < lockFailures+2; i++ {
		if rec := s.do(t, "POST", "/auth/passkey/finish", `{"id":"x"}`, "", ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("bad passkey finish: %d %s, want 401", rec.Code, rec.Body)
		}
	}
	if _, locked := s.st.Locked(); locked {
		t.Fatal("failed passkey assertions locked sign-in")
	}
}

func TestAccessModeKeepsPasskeyUnderLockout(t *testing.T) {
	s := newStack(t)
	tok := s.userToken(t)
	for i := 0; i < lockFailures; i++ {
		s.do(t, "POST", "/auth/recovery", `{"code":"AAAA-BBBB-CCCC"}`, tok, "")
	}
	if rec := s.do(t, "POST", "/auth/passkey/begin", `{}`, tok, ""); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("access mode, passkey begin while locked: %d, want 429 (unchanged)", rec.Code)
	}
	var me struct {
		Identity  string `json:"identity"`
		TOTPLogin bool   `json:"totp_login"`
	}
	if err := json.Unmarshal(s.do(t, "GET", "/auth/me", "", tok, "").Body.Bytes(), &me); err != nil || me.Identity != config.IdentityAccess || !me.TOTPLogin {
		t.Fatalf("me = %+v (%v), want identity access with TOTP login", me, err)
	}
}

func TestGateWithoutIdentityDeniesEverything(t *testing.T) {
	s := newPasskeyStack(t, Gate{})
	pk, _ := s.st.NewSessionVia("Safari", MethodPasskey)
	for _, rt := range append(append([]route(nil), browserRoutes...), satRoutes...) {
		if rec := s.do(t, rt.method, rt.path, rt.body, "", pk); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s with an empty gate: %d, want 403", rt.method, rt.path, rec.Code)
		}
	}
}

func TestLoginCeremoniesCannotEvictSessionCeremonies(t *testing.T) {
	c := newClock()
	st := newStore(t, c)
	if _, err := st.BeginStepUp("cookie-1"); err != nil {
		t.Fatal(err)
	}
	var stepUp string
	for k := range st.pending {
		stepUp = k
	}
	// a stranger's flood, over a minute of a moving clock
	for i := 0; i < 3*maxCeremonies; i++ {
		c.Advance(time.Second)
		if _, _, err := st.BeginPasskeyLogin(); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := st.pending[stepUp]; !ok || len(st.pending) != 1 {
		t.Fatalf("after a flood of logins the pool holds %d ceremonies (step-up kept: %v), want only the step-up", len(st.pending), ok)
	}
}

func TestClientIP(t *testing.T) {
	req := func(remote, xff string) *http.Request {
		r := httptest.NewRequest("GET", "http://"+testHost+"/", nil)
		r.RemoteAddr = remote
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	cases := []struct {
		name, trusted, remote, xff, want string
	}{
		{"no proxy trusted", "", "127.0.0.1:5000", "198.51.100.9", "127.0.0.1"},
		{"trusted proxy", "127.0.0.1", "127.0.0.1:5000", "198.51.100.9", "198.51.100.9"},
		{"trusted proxy, last hop wins", "127.0.0.1", "127.0.0.1:5000", "203.0.113.1, 198.51.100.9", "198.51.100.9"},
		{"other peer ignores the header", "127.0.0.1", "192.0.2.4:5000", "198.51.100.9", "192.0.2.4"},
		{"garbage header", "127.0.0.1", "127.0.0.1:5000", "not-an-ip", "127.0.0.1"},
		{"no header", "127.0.0.1", "127.0.0.1:5000", "", "127.0.0.1"},
	}
	for _, tc := range cases {
		if got := ClientIP(req(tc.remote, tc.xff), tc.trusted); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestLastPasskeyIsKept: the last passkey cannot be removed in either mode, even with a TOTP secret. Adding a
// passkey needs a passkey session, so an owner left with TOTP alone could never add one again from the browser.
func TestLastPasskeyIsKept(t *testing.T) {
	for _, tc := range []struct {
		name        string
		passkeyOnly bool
	}{{"passkey mode", true}, {"access mode", false}} {
		t.Run(tc.name, func(t *testing.T) {
			st := newStore(t, newClock())
			st.PasskeyOnly = tc.passkeyOnly
			if !st.HasTOTP() {
				t.Fatal("test needs a TOTP secret")
			}
			var al alertLog
			st.OnSecurity = al.add
			if _, err := st.DB.Exec(`INSERT INTO auth_passkeys(id, name, credential, created) VALUES ('pk-1', 'Mac', '{}', 1)`); err != nil {
				t.Fatal(err)
			}
			if _, err := st.RemovePasskey("pk-1"); !errors.Is(err, ErrLastFactor) {
				t.Fatalf("remove last passkey: err = %v, want the last-factor refusal", err)
			}
			if ps, _ := st.Passkeys(); len(ps) != 1 {
				t.Fatal("the last passkey was removed")
			}
			time.Sleep(50 * time.Millisecond)
			if n := al.count(); n != 0 {
				t.Fatalf("a refused removal sent %d alert(s)", n)
			}
		})
	}
}

// TestPasskeyModeEnrolmentShowsNoTOTP: an authenticator code cannot sign in without Access, so the enrolment answer
// offers no TOTP secret, only the recovery codes; behind Access it still offers both.
func TestPasskeyModeEnrolmentShowsNoTOTP(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stack    func(t *testing.T) *stack
		token    func(t *testing.T, s *stack) string
		wantTOTP bool
	}{
		{"passkey", func(t *testing.T) *stack { return newPasskeyStack(t, ownerGate()) }, func(*testing.T, *stack) string { return "" }, false},
		{"access", newStack, func(t *testing.T, s *stack) string { return s.userToken(t) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.stack(t)
			tok := tc.token(t, s)
			enrollURL, err := s.st.BeginEnroll()
			if err != nil {
				t.Fatal(err)
			}
			base := enrollURL[strings.Index(enrollURL, "/auth/enroll/"):]
			v := newVAuth(t)
			rec := s.do(t, "POST", base+"/begin", `{"name":"Touch ID"}`, tok, "")
			if rec.Code != 200 {
				t.Fatalf("enrol begin %d %s", rec.Code, rec.Body)
			}
			rec = s.do(t, "POST", base+"/finish", v.create(t, rec.Body.Bytes()), tok, "")
			if rec.Code != 200 {
				t.Fatalf("enrol finish %d %s", rec.Code, rec.Body)
			}
			var got struct {
				TOTP     *struct{ Secret string } `json:"totp"`
				Recovery []string                 `json:"recovery_codes"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if (got.TOTP != nil) != tc.wantTOTP || len(got.Recovery) != 10 {
				t.Fatalf("enrolment answer %s: TOTP shown %v, want %v, and 10 recovery codes", rec.Body, got.TOTP != nil, tc.wantTOTP)
			}
			if !tc.wantTOTP && strings.Contains(rec.Body.String(), "otpauth://") {
				t.Fatalf("enrolment answer carries a TOTP URI: %s", rec.Body)
			}
		})
	}
}
