package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// doWith is stack.do with extra cookies (the login ceremony's ticket).
func (s *stack) doWith(t *testing.T, method, target, body, token string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "http://"+testHost+target, strings.NewReader(body))
	r.Host = testHost
	r.Header.Set("Content-Type", "application/json")
	if method != "GET" {
		r.Header.Set("Origin", "https://"+testHost)
	}
	if token != "" {
		r.Header.Set(AccessHeader, token)
	}
	for _, c := range cookies {
		r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, r.WithContext(ctx))
	return rec
}

// ticketOf returns the login ceremony cookie a response set (nil when none).
func ticketOf(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == LoginTicketCookieName {
			return c
		}
	}
	return nil
}

// enrolOwner registers v's passkey through a one-time enrolment link.
func enrolOwner(t *testing.T, s *stack, v *vauth, tok string) {
	t.Helper()
	enrollURL, err := s.st.BeginEnroll()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(enrollURL)
	rec := s.do(t, "POST", u.Path+"/begin", `{"name":"Touch ID"}`, tok, "")
	if rec.Code != 200 {
		t.Fatalf("enrol begin %d %s", rec.Code, rec.Body)
	}
	if rec := s.do(t, "POST", u.Path+"/finish", v.create(t, rec.Body.Bytes()), tok, ""); rec.Code != 200 {
		t.Fatalf("enrol finish %d %s", rec.Code, rec.Body)
	}
}

// TestLoginCeremonyCannotBeFlooded: anyone can begin a login, so a login ceremony keeps no state on the server. Its
// challenge travels in a signed, short-lived cookie of the browser that began it; a flood of begins from elsewhere
// cannot evict the owner's pending login (T-54 review, M1).
func TestLoginCeremonyCannotBeFlooded(t *testing.T) {
	s := newPasskeyStack(t, ownerGate())
	v := newVAuth(t)
	enrolOwner(t, s, v, "")

	begin := s.do(t, "POST", "/auth/passkey/begin", `{}`, "", "")
	if begin.Code != 200 {
		t.Fatalf("login begin %d %s", begin.Code, begin.Body)
	}
	ticket := ticketOf(begin)
	if ticket == nil {
		t.Fatal("login begin set no ticket cookie")
	}
	if !ticket.Secure || !ticket.HttpOnly || ticket.SameSite != http.SameSiteStrictMode || ticket.Path != "/" ||
		ticket.MaxAge != int(ceremonyTTL/time.Second) || !strings.HasPrefix(ticket.Name, "__Host-") {
		t.Fatalf("ticket cookie attributes: %+v", ticket)
	}
	// A flood with a moving clock, as a stranger's script would send it.
	for i := 0; i < 20*maxCeremonies; i++ {
		s.c.Advance(200 * time.Millisecond)
		if rec := s.do(t, "POST", "/auth/passkey/begin", `{}`, "", ""); rec.Code != 200 {
			t.Fatalf("flood begin %d: %d", i, rec.Code)
		}
	}
	s.st.waMu.Lock()
	kept := len(s.st.pending)
	s.st.waMu.Unlock()
	if kept != 0 {
		t.Fatalf("%d ceremonies kept on the server after anonymous login begins, want 0", kept)
	}
	assertion := v.get(t, begin.Body.Bytes(), v.key)
	rec := s.doWith(t, "POST", "/auth/passkey/finish", assertion, "", ticket)
	if rec.Code != 200 {
		t.Fatalf("owner's login after the flood: %d %s", rec.Code, rec.Body)
	}
	if c := ticketOf(rec); c == nil || c.MaxAge >= 0 {
		t.Fatalf("finish did not clear the ticket cookie: %+v", c)
	}
	// The same assertion and ticket again: the challenge is spent.
	if rec := s.doWith(t, "POST", "/auth/passkey/finish", assertion, "", ticket); rec.Code != 401 {
		t.Fatalf("replayed login: %d %s, want 401", rec.Code, rec.Body)
	}
}

func TestLoginTicketIsChecked(t *testing.T) {
	s := newPasskeyStack(t, ownerGate())
	v := newVAuth(t)
	enrolOwner(t, s, v, "")
	begin := func() (*http.Cookie, []byte) {
		rec := s.do(t, "POST", "/auth/passkey/begin", `{}`, "", "")
		if rec.Code != 200 {
			t.Fatalf("begin %d", rec.Code)
		}
		return ticketOf(rec), rec.Body.Bytes()
	}

	// no ticket
	_, opts := begin()
	if rec := s.do(t, "POST", "/auth/passkey/finish", v.get(t, opts, v.key), "", ""); rec.Code != 401 {
		t.Fatalf("finish without a ticket: %d", rec.Code)
	}
	// a ticket altered by the client
	tk, opts := begin()
	bad := *tk
	b := []byte(bad.Value)
	b[3] ^= 1
	bad.Value = string(b)
	if rec := s.doWith(t, "POST", "/auth/passkey/finish", v.get(t, opts, v.key), "", &bad); rec.Code != 401 {
		t.Fatalf("finish with an altered ticket: %d", rec.Code)
	}
	// another login's ticket
	tkA, _ := begin()
	_, optsB := begin()
	if rec := s.doWith(t, "POST", "/auth/passkey/finish", v.get(t, optsB, v.key), "", tkA); rec.Code != 401 {
		t.Fatalf("finish with another login's ticket: %d", rec.Code)
	}
	// an expired ticket
	tk, opts = begin()
	s.c.Advance(ceremonyTTL + time.Second)
	if rec := s.doWith(t, "POST", "/auth/passkey/finish", v.get(t, opts, v.key), "", tk); rec.Code != 401 {
		t.Fatalf("finish with an expired ticket: %d", rec.Code)
	}
	// a ticket from before a restart (another signing key)
	tk, opts = begin()
	s.st.ticketKey = nil
	if rec := s.doWith(t, "POST", "/auth/passkey/finish", v.get(t, opts, v.key), "", tk); rec.Code != 401 {
		t.Fatalf("finish with a ticket signed by another key: %d", rec.Code)
	}
	// and the proper pair works
	tk, opts = begin()
	if rec := s.doWith(t, "POST", "/auth/passkey/finish", v.get(t, opts, v.key), "", tk); rec.Code != 200 {
		t.Fatalf("finish %d %s", rec.Code, rec.Body)
	}
}

// TestMissingTicketIsNotAGuess: a finish without a valid ticket (a second tab, an expired or restarted login) is
// refused but does not count toward the lockout, in either mode: it says nothing about a code.
func TestMissingTicketIsNotAGuess(t *testing.T) {
	s := newStack(t) // access mode: passkey failures count there
	tok := s.userToken(t)
	bad := &http.Cookie{Name: LoginTicketCookieName, Value: "bm9wZQ.bm9wZQ"}
	for i := 0; i < lockFailures+1; i++ {
		if rec := s.do(t, "POST", "/auth/passkey/finish", `{"id":"x"}`, tok, ""); rec.Code != 401 {
			t.Fatalf("finish without a ticket: %d %s", rec.Code, rec.Body)
		}
		if rec := s.doWith(t, "POST", "/auth/passkey/finish", `{"id":"x"}`, tok, bad); rec.Code != 401 {
			t.Fatalf("finish with a forged ticket: %d %s", rec.Code, rec.Body)
		}
	}
	if _, locked := s.st.Locked(); locked {
		t.Fatal("finishes without a valid ticket locked sign-in")
	}
	var fails int
	_ = s.st.DB.QueryRow(`SELECT count(*) FROM auth_failures`).Scan(&fails)
	if fails != 0 {
		t.Fatalf("%d failures recorded, want 0", fails)
	}
}
