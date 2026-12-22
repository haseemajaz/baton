package auth

import (
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"baton/internal/credentials"
)

// noWrite is the server role's credential store as serve sees it under
// ProtectSystem=strict: readable, never writable. Every Set is a test failure.
type noWrite struct {
	credentials.Store
	t    *testing.T
	sets atomic.Int32
}

func (n *noWrite) Set(name, _ string) error {
	n.sets.Add(1)
	n.t.Errorf("serve wrote credential %q; /etc/baton/credentials is read-only for serve", name)
	return credentials.ErrNotFound
}

func TestInitSecrets(t *testing.T) {
	st := newStore(t, newClock())
	st.Creds = credentials.NewMemory()
	created, err := st.InitSecrets()
	if err != nil || len(created) != 2 {
		t.Fatalf("InitSecrets = %v, %v; want totp and pepper", created, err)
	}
	totp, _ := st.Creds.Get(credTOTP)
	pep, _ := st.Creds.Get(credPepper)
	if totp == "" || len(pep) != 64 {
		t.Fatalf("totp %q pepper %q", totp, pep)
	}
	again, err := st.InitSecrets()
	if err != nil || len(again) != 0 {
		t.Fatalf("second InitSecrets = %v, %v; want nothing created", again, err)
	}
	if v, _ := st.Creds.Get(credTOTP); v != totp {
		t.Fatal("InitSecrets replaced an existing TOTP secret")
	}
	if v, _ := st.Creds.Get(credPepper); v != pep {
		t.Fatal("InitSecrets replaced an existing pepper")
	}
}

// TestServeNeverWritesCredentials walks enrolment, TOTP and recovery login
// and recovery-code regeneration with a read-only credential store.
func TestServeNeverWritesCredentials(t *testing.T) {
	s := newStack(t)
	ro := &noWrite{Store: s.st.Creds, t: t}
	s.st.Creds = ro
	enrollURL, err := s.st.BeginEnroll()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(enrollURL)
	tok := s.userToken(t)
	v := newVAuth(t)
	rec := s.do(t, "POST", u.Path+"/begin", `{"name":"Touch ID"}`, tok, "")
	if rec.Code != 200 {
		t.Fatalf("enrol begin %d %s", rec.Code, rec.Body)
	}
	rec = s.do(t, "POST", u.Path+"/finish", v.create(t, rec.Body.Bytes()), tok, "")
	secret, _ := s.st.TOTPSecret()
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), secret) || !strings.Contains(rec.Body.String(), "recovery_codes\":[") {
		t.Fatalf("enrol finish %d %s", rec.Code, rec.Body)
	}
	// the enrolment's own session is a fresh passkey session, which may replace the recovery codes
	ck, err := http.ParseSetCookie(rec.Header().Get("Set-Cookie"))
	if err != nil {
		t.Fatal(err)
	}
	if rec := s.do(t, "POST", "/auth/recovery/regenerate", `{}`, tok, ck.Value); rec.Code != 200 {
		t.Fatalf("regenerate %d %s", rec.Code, rec.Body)
	}
	// A second enrolment (another device) does not show the TOTP secret again.
	enrollURL, _ = s.st.BeginEnroll()
	u, _ = url.Parse(enrollURL)
	v2 := newVAuth(t)
	rec = s.do(t, "POST", u.Path+"/begin", `{"name":"iPhone"}`, tok, "")
	rec = s.do(t, "POST", u.Path+"/finish", v2.create(t, rec.Body.Bytes()), tok, "")
	if rec.Code != 200 || strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("second enrol %d %s", rec.Code, rec.Body)
	}
	if n := ro.sets.Load(); n != 0 {
		t.Fatalf("%d credential writes during serve", n)
	}
}

// TestEnrollWithoutSecrets: serve cannot create the secrets, so an enrolment
// link opened before `baton auth enroll` created them is refused with a hint.
func TestEnrollWithoutSecrets(t *testing.T) {
	s := newStack(t)
	ro := &noWrite{Store: credentials.NewMemory(), t: t}
	s.st.Creds = ro
	enrollURL, err := s.st.BeginEnroll()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(enrollURL)
	rec := s.do(t, "POST", u.Path+"/begin", `{"name":"Touch ID"}`, s.userToken(t), "")
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "baton auth enroll") {
		t.Fatalf("enrol begin without secrets: %d %s", rec.Code, rec.Body)
	}
	if n := ro.sets.Load(); n != 0 {
		t.Fatalf("%d credential writes", n)
	}
}
