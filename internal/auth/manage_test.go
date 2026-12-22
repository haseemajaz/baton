package auth

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// addFakePasskey stores a passkey row directly (the routes under test refuse before they read it).
func addFakePasskey(t *testing.T, st *Store, id, name string) {
	t.Helper()
	if _, err := st.DB.Exec(`INSERT INTO auth_passkeys(id, name, credential, created) VALUES (?, ?, '{}', ?)`, id, name, st.now().Unix()); err != nil {
		t.Fatal(err)
	}
}

// TestManagingSignInNeedsAFreshPasskeySession: adding or removing a passkey and replacing the recovery codes change who
// can sign in, so they need a session signed in with a passkey that confirmed one within the last five minutes. A
// recovery code (break-glass) or a TOTP code must not be enough to take the account over, in either identity mode.
func TestManagingSignInNeedsAFreshPasskeySession(t *testing.T) {
	modes := []struct {
		name  string
		stack func(t *testing.T) *stack
		token func(t *testing.T, s *stack) string
	}{
		{"access", newStack, func(t *testing.T, s *stack) string { return s.userToken(t) }},
		{"passkey", func(t *testing.T) *stack { return newPasskeyStack(t, ownerGate()) }, func(*testing.T, *stack) string { return "" }},
	}
	routes := []struct{ name, path, body string }{
		{"register begin", "/auth/passkey/register/begin", `{"name":"Attacker"}`},
		{"register finish", "/auth/passkey/register/finish", `{}`},
		{"remove", "/auth/passkey/pk-1/remove", `{}`},
		{"regenerate", "/auth/recovery/regenerate", `{}`},
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			s := m.stack(t)
			tok := m.token(t, s)
			addFakePasskey(t, s.st, "pk-1", "Alex's Mac")
			addFakePasskey(t, s.st, "pk-2", "Alex's iPhone")
			if _, err := s.st.RecoveryCodes(); err != nil {
				t.Fatal(err)
			}
			rc, _ := s.st.NewSessionVia("Safari", MethodRecovery)
			tp, _ := s.st.NewSessionVia("Safari", MethodTOTP)
			stale, _ := s.st.NewSessionVia("Safari", MethodPasskey)
			s.c.Advance(StepUpWindow + time.Second)
			// a TOTP session cannot become a passkey session by a step-up stamp either
			if _, err := s.st.DB.Exec(`UPDATE auth_sessions SET passkey_at = ? WHERE hash = ?`, s.c.Now().Unix(), hashToken(tp)); err != nil {
				t.Fatal(err)
			}
			sessions := []struct {
				name, cookie, want string
			}{
				{"recovery session", rc, "passkey_session_required"},
				{"totp session", tp, "passkey_session_required"},
				{"passkey session without a fresh check", stale, "step-up:"},
			}
			before, _ := s.st.RecoveryLeft()
			for _, r := range routes {
				for _, se := range sessions {
					rec := s.do(t, "POST", r.path, r.body, tok, se.cookie)
					if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), se.want) {
						t.Errorf("%s from a %s: %d %s, want 403 naming %q", r.name, se.name, rec.Code, rec.Body, se.want)
					}
				}
			}
			if ps, _ := s.st.Passkeys(); len(ps) != 2 {
				t.Fatalf("passkeys after the refused calls: %d, want 2", len(ps))
			}
			if after, _ := s.st.RecoveryLeft(); after != before {
				t.Fatalf("recovery codes changed from %d to %d by a refused call", before, after)
			}

			// A passkey session with a fresh check may.
			fresh, _ := s.st.NewSessionVia("Safari", MethodPasskey)
			if rec := s.do(t, "POST", "/auth/recovery/regenerate", `{}`, tok, fresh); rec.Code != 200 {
				t.Fatalf("regenerate from a fresh passkey session: %d %s", rec.Code, rec.Body)
			}
			if rec := s.do(t, "POST", "/auth/passkey/pk-1/remove", `{}`, tok, fresh); rec.Code != 200 {
				t.Fatalf("remove from a fresh passkey session: %d %s", rec.Code, rec.Body)
			}
			if rec := s.do(t, "POST", "/auth/passkey/register/begin", `{"name":"iPad"}`, tok, fresh); rec.Code != 200 {
				t.Fatalf("register begin from a fresh passkey session: %d %s", rec.Code, rec.Body)
			}
		})
	}
}

// TestLogoutAllKeepsPasskeys: any session may end every session (a stolen device is signed out from a recovery
// session too), and it never touches the passkeys or the recovery codes.
func TestLogoutAllKeepsPasskeys(t *testing.T) {
	s := newPasskeyStack(t, ownerGate())
	addFakePasskey(t, s.st, "pk-1", "Alex's Mac")
	if _, err := s.st.RecoveryCodes(); err != nil {
		t.Fatal(err)
	}
	other, _ := s.st.NewSessionVia("Safari", MethodPasskey)
	rc, _ := s.st.NewSessionVia("Safari", MethodRecovery)
	rec := s.do(t, "POST", "/auth/logout-all", `{}`, "", rc)
	if rec.Code != 200 {
		t.Fatalf("logout-all from a recovery session: %d %s", rec.Code, rec.Body)
	}
	if _, ok := s.st.Session(other); ok {
		t.Fatal("logout-all left another session alive")
	}
	if ps, _ := s.st.Passkeys(); len(ps) != 1 {
		t.Fatalf("logout-all removed passkeys: %d left", len(ps))
	}
	if n, _ := s.st.RecoveryLeft(); n != 10 {
		t.Fatalf("logout-all changed the recovery codes: %d left", n)
	}
}

// alertLog collects alerts, which are sent from their own goroutine.
type alertLog struct {
	mu  sync.Mutex
	got []string
}

func (a *alertLog) add(title, body string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.got = append(a.got, title+": "+body)
}

func (a *alertLog) all() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.got...)
}

func (a *alertLog) count() int { return len(a.all()) }

// has waits up to 2 s for an alert containing want.
func (a *alertLog) has(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		for _, g := range a.all() {
			if strings.Contains(g, want) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no alert containing %q; alerts: %q", want, a.all())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSecurityAlerts: a recovery-code sign-in and every passkey added or removed send an alert (Telegram), so a
// takeover attempt is seen at once. The alert names the passkey, never a code.
func TestSecurityAlerts(t *testing.T) {
	s := newPasskeyStack(t, ownerGate())
	var al alertLog
	s.st.OnSecurity = al.add

	// Enrolment adds the first passkey.
	enrollURL, err := s.st.BeginEnroll()
	if err != nil {
		t.Fatal(err)
	}
	base := enrollURL[strings.Index(enrollURL, "/auth/enroll/"):]
	v := newVAuth(t)
	rec := s.do(t, "POST", base+"/begin", `{"name":"Touch ID"}`, "", "")
	if rec.Code != 200 {
		t.Fatalf("enrol begin %d %s", rec.Code, rec.Body)
	}
	rec = s.do(t, "POST", base+"/finish", v.create(t, rec.Body.Bytes()), "", "")
	if rec.Code != 200 {
		t.Fatalf("enrol finish %d %s", rec.Code, rec.Body)
	}
	al.has(t, `"Touch ID" was added`)
	var enrolled struct {
		Recovery []string `json:"recovery_codes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &enrolled); err != nil || len(enrolled.Recovery) == 0 {
		t.Fatalf("enrol result %s (%v)", rec.Body, err)
	}
	ck, err := http.ParseSetCookie(rec.Header().Get("Set-Cookie"))
	if err != nil {
		t.Fatal(err)
	}

	// A second passkey from the (fresh) enrolment session, then removed.
	v2 := newVAuth(t)
	rec = s.do(t, "POST", "/auth/passkey/register/begin", `{"name":"iPhone"}`, "", ck.Value)
	if rec.Code != 200 {
		t.Fatalf("register begin %d %s", rec.Code, rec.Body)
	}
	if rec := s.do(t, "POST", "/auth/passkey/register/finish", v2.create(t, rec.Body.Bytes()), "", ck.Value); rec.Code != 200 {
		t.Fatalf("register finish %d %s", rec.Code, rec.Body)
	}
	al.has(t, `"iPhone" was added`)
	ps, _ := s.st.Passkeys()
	var iphone string
	for _, p := range ps {
		if p.Name == "iPhone" {
			iphone = p.ID
		}
	}
	if rec := s.do(t, "POST", "/auth/passkey/"+iphone+"/remove", `{}`, "", ck.Value); rec.Code != 200 {
		t.Fatalf("remove %d %s", rec.Code, rec.Body)
	}
	al.has(t, `"iPhone" was removed`)

	// New recovery codes, from the fresh session.
	rec = s.do(t, "POST", "/auth/recovery/regenerate", `{}`, "", ck.Value)
	if rec.Code != 200 {
		t.Fatalf("regenerate %d %s", rec.Code, rec.Body)
	}
	var regen struct {
		Codes []string `json:"codes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &regen); err != nil || len(regen.Codes) == 0 {
		t.Fatalf("regenerate answer %s", rec.Body)
	}
	al.has(t, "recovery codes were replaced")

	// A recovery-code sign-in.
	if rec := s.do(t, "POST", "/auth/recovery", `{"code":"`+regen.Codes[0]+`"}`, "", ""); rec.Code != 200 {
		t.Fatalf("recovery sign-in %d %s", rec.Code, rec.Body)
	}
	al.has(t, "signed in with a recovery code")
	for _, g := range al.all() {
		for _, c := range append(regen.Codes, enrolled.Recovery...) {
			if strings.Contains(g, c) {
				t.Fatalf("an alert carries a recovery code: %q", g)
			}
		}
	}
}

// TestSecurityAlertsDoNotDelayTheAnswer: a slow notifier (Telegram) must not hold the response.
func TestSecurityAlertsDoNotDelayTheAnswer(t *testing.T) {
	s := newPasskeyStack(t, ownerGate())
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	s.st.OnSecurity = func(string, string) { <-release }
	if _, err := s.st.RecoveryCodes(); err != nil {
		t.Fatal(err)
	}
	fresh, _ := s.st.NewSessionVia("Safari", MethodPasskey)
	done := make(chan int, 1)
	go func() { done <- s.do(t, "POST", "/auth/recovery/regenerate", `{}`, "", fresh).Code }()
	select {
	case code := <-done:
		if code != 200 {
			t.Fatalf("regenerate %d", code)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("the answer waited for the alert")
	}
}
