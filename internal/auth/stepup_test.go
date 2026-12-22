package auth

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestStepUpFreshness: a session born from a passkey has a fresh assertion for five minutes; after
// that, and for any other login method, the autopilot's switches are refused until a step-up.
func TestStepUpFreshness(t *testing.T) {
	s := newStack(t)
	fresh := func(cookie string) string {
		t.Helper()
		rec := s.do(t, "GET", "/api/test/fresh", "", s.userToken(t), cookie)
		if rec.Code != 200 {
			t.Fatalf("fresh: %d %s", rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	totp := s.login(t) // advances the clock by a TOTP step, so it goes first
	pk, err := s.st.NewSessionVia("Safari", MethodPasskey)
	if err != nil {
		t.Fatal(err)
	}
	if fresh(pk) != "true" || fresh(totp) != "false" {
		t.Fatalf("a passkey login is fresh and a TOTP login is not: %s %s", fresh(pk), fresh(totp))
	}
	s.c.Advance(4*time.Minute + 59*time.Second)
	if fresh(pk) != "true" {
		t.Fatal("not fresh just inside five minutes")
	}
	s.c.Advance(2 * time.Second)
	if fresh(pk) != "false" {
		t.Fatal("still fresh after five minutes: a session born from a passkey long ago must not count")
	}
	// a step-up (a verified assertion) renews it, for the session it was made in only
	if err := s.st.StepUp(pk); err != nil {
		t.Fatal(err)
	}
	if fresh(pk) != "true" || fresh(totp) != "false" {
		t.Fatalf("after the step-up: %s %s", fresh(pk), fresh(totp))
	}
	if err := s.st.StepUp("no-such-session"); err == nil {
		t.Fatal("a step-up for an unknown session succeeded")
	}
	// the clock going backwards never makes an old assertion fresh
	if (Session{PasskeyAt: s.c.Now().Add(time.Hour)}).Fresh(s.c.Now()) {
		t.Fatal("an assertion from the future is fresh")
	}
	if (Session{}).Fresh(s.c.Now()) {
		t.Fatal("no assertion is fresh")
	}
}

// TestStepUpRoutes: both need a session; a failed assertion stamps nothing and counts as a login failure.
func TestStepUpRoutes(t *testing.T) {
	s := newStack(t)
	for _, path := range []string{"/auth/stepup/begin", "/auth/stepup/finish"} {
		if rec := s.do(t, "POST", path, "{}", s.userToken(t), ""); rec.Code != 401 {
			t.Fatalf("%s without a session: %d", path, rec.Code)
		}
	}
	pk, err := s.st.NewSessionVia("Safari", MethodPasskey)
	if err != nil {
		t.Fatal(err)
	}
	s.c.Advance(10 * time.Minute) // the session's own assertion is old
	rec := s.do(t, "POST", "/auth/stepup/finish", `{"id":"x"}`, s.userToken(t), pk)
	if rec.Code != 401 || !strings.Contains(rec.Body.String(), "failed") {
		t.Fatalf("a bad assertion: %d %s", rec.Code, rec.Body)
	}
	if rec := s.do(t, "GET", "/api/test/fresh", "", s.userToken(t), pk); rec.Body.String() != "false" {
		t.Fatal("a failed step-up stamped the session")
	}
}

// m4: a session that was not signed in with a passkey is refused a step-up with a clear message
// (flagged for the UI, so it does not ask in a loop), at begin and at finish.
func TestStepUpRefusedForANonPasskeySession(t *testing.T) {
	s := newStack(t)
	totp := s.login(t)
	for _, path := range []string{"/auth/stepup/begin", "/auth/stepup/finish"} {
		rec := s.do(t, "POST", path, "{}", s.userToken(t), totp)
		if rec.Code != 403 || !strings.Contains(rec.Body.String(), "not signed in with a passkey") || !strings.Contains(rec.Body.String(), "passkey_session_required") {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	if rec := s.do(t, "GET", "/api/test/fresh", "", s.userToken(t), totp); rec.Body.String() != "false" {
		t.Fatal("a refused step-up stamped the session")
	}
}

// m4: the step-up ceremony is bound to the session it was begun in, and is not a login ceremony: an
// assertion for one cannot finish the other, nor a step-up of another session. A step-up that
// follows the rules stamps its own session only.
func TestStepUpCeremonyIsBoundToTheSession(t *testing.T) {
	s := newStack(t)
	tok := s.userToken(t)
	// enrol a passkey
	enrollURL, err := s.st.BeginEnroll()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(enrollURL)
	v := newVAuth(t)
	rec := s.do(t, "POST", u.Path+"/begin", `{"name":"Touch ID"}`, tok, "")
	if rec.Code != 200 {
		t.Fatalf("enrol begin %d %s", rec.Code, rec.Body)
	}
	if rec := s.do(t, "POST", u.Path+"/finish", v.create(t, rec.Body.Bytes()), tok, ""); rec.Code != 200 {
		t.Fatalf("enrol finish %d %s", rec.Code, rec.Body)
	}
	a, err := s.st.NewSessionVia("Safari", MethodPasskey)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.st.NewSessionVia("Chrome", MethodPasskey)
	if err != nil {
		t.Fatal(err)
	}
	s.c.Advance(10 * time.Minute) // both sessions' own assertions are old
	fresh := func(cookie string) bool {
		return s.do(t, "GET", "/api/test/fresh", "", tok, cookie).Body.String() == "true"
	}
	if fresh(a) || fresh(b) {
		t.Fatal("sessions fresh before the step-up")
	}
	begin := func(cookie string) []byte {
		rec := s.do(t, "POST", "/auth/stepup/begin", "{}", tok, cookie)
		if rec.Code != 200 {
			t.Fatalf("step-up begin %d %s", rec.Code, rec.Body)
		}
		return rec.Body.Bytes()
	}
	// an assertion begun in session A does not finish a step-up in session B
	optsA := begin(a)
	assertionA := v.get(t, optsA, v.key)
	if rec := s.do(t, "POST", "/auth/stepup/finish", assertionA, tok, b); rec.Code != 401 {
		t.Fatalf("A's assertion finished B's step-up: %d %s", rec.Code, rec.Body)
	}
	if fresh(a) || fresh(b) {
		t.Fatal("a refused step-up stamped a session")
	}
	// a login ceremony does not finish a step-up
	login := s.do(t, "POST", "/auth/passkey/begin", "{}", tok, "")
	if rec := s.do(t, "POST", "/auth/stepup/finish", v.get(t, login.Body.Bytes(), v.key), tok, a); rec.Code != 401 {
		t.Fatalf("a login assertion finished a step-up: %d %s", rec.Code, rec.Body)
	}
	// and a step-up assertion does not log anyone in
	optsA = begin(a)
	if rec := s.do(t, "POST", "/auth/passkey/finish", v.get(t, optsA, v.key), tok, ""); rec.Code != 401 {
		t.Fatalf("a step-up assertion logged in: %d %s", rec.Code, rec.Body)
	}
	// the proper pair: session A only
	optsA = begin(a)
	if rec := s.do(t, "POST", "/auth/stepup/finish", v.get(t, optsA, v.key), tok, a); rec.Code != 200 {
		t.Fatalf("step-up finish %d %s", rec.Code, rec.Body)
	}
	if !fresh(a) || fresh(b) {
		t.Fatalf("after A's step-up: A %v, B %v", fresh(a), fresh(b))
	}
}
