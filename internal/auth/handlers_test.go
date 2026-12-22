package auth

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestLoginHandlers(t *testing.T) {
	s := newStack(t)
	fired := 0
	s.st.OnLockout = func(int) { fired++ }
	tok := s.userToken(t)
	secret, _ := s.st.TOTPSecret()
	codes, err := s.st.RecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name, path, body string
		want             int
	}{
		{"bad json", "/auth/totp", `{`, 400},
		{"wrong totp", "/auth/totp", `{"code":"000000"}`, 401},
		{"good totp", "/auth/totp", `{"code":"` + s.code(secret, 0) + `"}`, 200},
		{"replayed totp", "/auth/totp", `{"code":"` + s.code(secret, 0) + `"}`, 401},
		{"good recovery", "/auth/recovery", `{"code":"` + codes[0] + `"}`, 200},
		{"used recovery", "/auth/recovery", `{"code":"` + codes[0] + `"}`, 401},
	}
	for _, tc := range cases {
		rec := s.do(t, "POST", tc.path, tc.body, tok, "")
		if rec.Code != tc.want {
			t.Fatalf("%s: %d %s, want %d", tc.name, rec.Code, rec.Body, tc.want)
		}
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("%s: response carries the TOTP secret", tc.name)
		}
	}
	// Three failures so far; two more lock login.
	for range 2 {
		_ = s.do(t, "POST", "/auth/totp", `{"code":"111111"}`, tok, "")
	}
	rec := s.do(t, "POST", "/auth/totp", `{"code":"`+s.code(secret, 30*time.Second)+`"}`, tok, "")
	if rec.Code != 429 {
		t.Fatalf("login while locked: %d %s, want 429", rec.Code, rec.Body)
	}
	var locked struct {
		Error       string `json:"error"`
		LockedUntil string `json:"locked_until"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &locked); err != nil || locked.LockedUntil == "" || locked.Error == "" {
		t.Fatalf("429 body %s", rec.Body)
	}
	if ra := rec.Header().Get("Retry-After"); ra == "" || ra == "0" {
		t.Fatalf("Retry-After = %q", ra)
	}
	if rec := s.do(t, "POST", "/auth/passkey/begin", `{}`, tok, ""); rec.Code != 429 {
		t.Fatalf("passkey begin while locked: %d", rec.Code)
	}
	if fired != 1 {
		t.Fatalf("OnLockout fired %d, want 1", fired)
	}

	// After the lock, two sessions; logout-all ends both.
	s.c.Advance(16 * time.Minute)
	a := s.login(t)
	b := s.login(t)
	tok = s.userToken(t)
	if rec := s.do(t, "POST", "/auth/logout-all", `{}`, tok, ""); rec.Code != 401 {
		t.Fatalf("logout-all without session: %d", rec.Code)
	}
	// New recovery codes need a session signed in with a passkey (TestManagingSignInNeedsAFreshPasskeySession).
	if rec := s.do(t, "POST", "/auth/recovery/regenerate", `{}`, tok, a); rec.Code != 403 {
		t.Fatalf("regenerate from a TOTP session: %d %s", rec.Code, rec.Body)
	}
	pk, err := s.st.NewSessionVia("Safari", MethodPasskey)
	if err != nil {
		t.Fatal(err)
	}
	rec = s.do(t, "POST", "/auth/recovery/regenerate", `{}`, tok, pk)
	var regen struct {
		Codes []string `json:"codes"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &regen) != nil || len(regen.Codes) != 10 {
		t.Fatalf("regenerate %d %s", rec.Code, rec.Body)
	}
	if rec := s.do(t, "POST", "/auth/logout-all", `{}`, tok, a); rec.Code != 200 {
		t.Fatalf("logout-all %d %s", rec.Code, rec.Body)
	}
	for _, v := range []string{a, b} {
		if rec := s.do(t, "GET", "/api/overview", "", tok, v); rec.Code != 401 {
			t.Fatalf("session survived logout-all: %d", rec.Code)
		}
	}
}
