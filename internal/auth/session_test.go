package auth

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestSessionIdleAndAbsoluteExpiry(t *testing.T) {
	c := newClock()
	st := newStore(t, c)

	t.Run("idle", func(t *testing.T) {
		v, err := st.NewSession("Safari")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := st.Session(v); !ok {
			t.Fatal("fresh session refused")
		}
		c.Advance(11*time.Hour + 59*time.Minute)
		if _, ok := st.Session(v); !ok {
			t.Fatal("session refused before 12 h idle")
		}
		c.Advance(12*time.Hour + time.Second)
		if _, ok := st.Session(v); ok {
			t.Fatal("session accepted after 12 h idle")
		}
	})

	t.Run("absolute", func(t *testing.T) {
		v, err := st.NewSession("Safari")
		if err != nil {
			t.Fatal(err)
		}
		start := c.Now()
		for c.Now().Sub(start) < 7*24*time.Hour-11*time.Hour {
			c.Advance(11 * time.Hour)
			if _, ok := st.Session(v); !ok {
				t.Fatalf("active session refused at %s", c.Now().Sub(start))
			}
		}
		c.Advance(start.Add(7*24*time.Hour + time.Second).Sub(c.Now()))
		if _, ok := st.Session(v); ok {
			t.Fatal("session accepted after 7 days")
		}
	})

	t.Run("unknown, empty and revoked", func(t *testing.T) {
		if _, ok := st.Session(""); ok {
			t.Fatal("empty cookie accepted")
		}
		if _, ok := st.Session("not-a-session"); ok {
			t.Fatal("unknown cookie accepted")
		}
		a, _ := st.NewSession("a")
		b, _ := st.NewSession("b")
		if err := st.Revoke(a); err != nil {
			t.Fatal(err)
		}
		if _, ok := st.Session(a); ok {
			t.Fatal("revoked session accepted")
		}
		if _, ok := st.Session(b); !ok {
			t.Fatal("other session lost on single revoke")
		}
		n, err := st.RevokeAll()
		if err != nil || n < 1 {
			t.Fatalf("RevokeAll = %d, %v", n, err)
		}
		if _, ok := st.Session(b); ok {
			t.Fatal("session survived RevokeAll")
		}
	})

	t.Run("stored hashed", func(t *testing.T) {
		v, _ := st.NewSession("a")
		if len(v) < 43 {
			t.Fatalf("cookie value %d chars, want 256-bit", len(v))
		}
		var n int
		if err := st.DB.QueryRow(`SELECT count(*) FROM auth_sessions WHERE hash = ?`, v).Scan(&n); err != nil || n != 0 {
			t.Fatalf("plaintext session in DB (n=%d, %v)", n, err)
		}
	})
}

func TestSessionCookieAttributes(t *testing.T) {
	check := func(t *testing.T, raw string, wantDelete bool) {
		t.Helper()
		ck, err := http.ParseSetCookie(raw)
		if err != nil {
			t.Fatal(err)
		}
		if ck.Name != "__Host-baton" || !ck.Secure || !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode || ck.Path != "/" || ck.Domain != "" {
			t.Fatalf("cookie attributes wrong: %q", raw)
		}
		for _, attr := range []string{"Secure", "HttpOnly", "SameSite=Strict", "Path=/"} {
			if !strings.Contains(raw, attr) {
				t.Fatalf("Set-Cookie %q lacks %s", raw, attr)
			}
		}
		if wantDelete != (ck.MaxAge < 0) {
			t.Fatalf("Max-Age %d in %q", ck.MaxAge, raw)
		}
	}
	t.Run("helper", func(t *testing.T) {
		check(t, SessionCookie("v").String(), false)
		check(t, ClearSessionCookie().String(), true)
	})
	t.Run("login and logout", func(t *testing.T) {
		s := newStack(t)
		secret, _ := s.st.TOTPSecret()
		rec := s.do(t, "POST", "/auth/totp", `{"code":"`+s.code(secret, 0)+`"}`, s.userToken(t), "")
		if rec.Code != 200 {
			t.Fatalf("totp login %d %s", rec.Code, rec.Body)
		}
		raw := rec.Header().Get("Set-Cookie")
		check(t, raw, false)
		ck, _ := http.ParseSetCookie(raw)
		if ck.MaxAge != int((7 * 24 * time.Hour).Seconds()) {
			t.Fatalf("Max-Age = %d, want 7 days", ck.MaxAge)
		}
		rec = s.do(t, "POST", "/auth/logout", `{}`, s.userToken(t), ck.Value)
		if rec.Code != 200 {
			t.Fatalf("logout %d %s", rec.Code, rec.Body)
		}
		check(t, rec.Header().Get("Set-Cookie"), true)
		if _, ok := s.st.Session(ck.Value); ok {
			t.Fatal("session alive after logout")
		}
	})
}

func TestEnrollTokenOneUseTenMinutes(t *testing.T) {
	c := newClock()
	st := newStore(t, c)
	url, err := st.BeginEnroll()
	if err != nil {
		t.Fatal(err)
	}
	const prefix = "https://" + testHost + "/auth/enroll/"
	if !strings.HasPrefix(url, prefix) {
		t.Fatalf("url = %s", url)
	}
	tok := strings.TrimPrefix(url, prefix)
	if len(tok) < 43 || strings.Contains(tok, "/") {
		t.Fatalf("token %q is not a 256-bit URL-safe value", tok)
	}
	var n int
	if err := st.DB.QueryRow(`SELECT count(*) FROM auth_enroll WHERE hash = ?`, tok).Scan(&n); err != nil || n != 0 {
		t.Fatal("plaintext enrol token in DB")
	}
	if err := st.CheckEnroll(tok); err != nil {
		t.Fatalf("fresh token: %v", err)
	}
	if err := st.CheckEnroll("wrong"); err == nil {
		t.Fatal("wrong token accepted")
	}
	c.Advance(9 * time.Minute)
	if err := st.ConsumeEnroll(tok); err != nil {
		t.Fatalf("token at 9 min: %v", err)
	}
	if err := st.ConsumeEnroll(tok); err == nil {
		t.Fatal("token used twice")
	}
	if err := st.CheckEnroll(tok); err == nil {
		t.Fatal("consumed token still checks")
	}

	url2, _ := st.BeginEnroll()
	tok2 := strings.TrimPrefix(url2, prefix)
	c.Advance(10*time.Minute + time.Second)
	if err := st.CheckEnroll(tok2); err == nil {
		t.Fatal("token accepted after 10 minutes")
	}
	if err := st.ConsumeEnroll(tok2); err == nil {
		t.Fatal("expired token consumed")
	}
}

func TestLockoutAfterFiveFailures(t *testing.T) {
	c := newClock()
	st := newStore(t, c)
	fired := 0
	st.OnLockout = func(int) { fired++ }
	fail := func() bool { return false }
	pass := func() bool { return true }

	for i := range 4 {
		ok, _, err := st.Attempt(fail)
		if ok || err != nil {
			t.Fatalf("attempt %d: ok=%v err=%v", i, ok, err)
		}
		c.Advance(time.Minute)
	}
	if _, locked := st.Locked(); locked {
		t.Fatal("locked after 4 failures")
	}
	if ok, _, _ := st.Attempt(fail); ok {
		t.Fatal("failing check passed")
	}
	until, locked := st.Locked()
	if !locked || !until.Equal(c.Now().Add(15*time.Minute)) {
		t.Fatalf("Locked = %v until %v, want 15 min from the 5th failure", locked, until)
	}
	if fired != 1 {
		t.Fatalf("OnLockout fired %d times, want 1", fired)
	}
	// While locked even a correct factor is refused and nothing is checked.
	checked := false
	ok, lu, err := st.Attempt(func() bool { checked = true; return true })
	if ok || checked || err != nil || lu.IsZero() {
		t.Fatalf("attempt while locked: ok=%v checked=%v until=%v err=%v", ok, checked, lu, err)
	}
	c.Advance(14 * time.Minute)
	if ok, _, _ := st.Attempt(pass); ok {
		t.Fatal("unlocked before 15 min")
	}
	if fired != 1 {
		t.Fatalf("OnLockout fired %d times, want 1", fired)
	}
	c.Advance(time.Minute + time.Second)
	if ok, _, _ := st.Attempt(pass); !ok {
		t.Fatal("still locked after 15 min")
	}

	// Failures spread over more than 15 minutes do not lock.
	c.Advance(time.Hour)
	for range 4 {
		_, _, _ = st.Attempt(fail)
	}
	c.Advance(16 * time.Minute)
	_, _, _ = st.Attempt(fail)
	if _, locked := st.Locked(); locked {
		t.Fatal("locked by failures spread over 16 minutes")
	}
	if fired != 1 {
		t.Fatalf("OnLockout fired %d times, want 1", fired)
	}
}

// TestLockoutAlertAtMostHourly: without Access anyone can lock code sign-in every 15 minutes; the alert is sent at
// most once an hour and says how many lockouts it stands for.
func TestLockoutAlertAtMostHourly(t *testing.T) {
	c := newClock()
	st := newStore(t, c)
	var got []int
	st.OnLockout = func(missed int) { got = append(got, missed) }
	lock := func() {
		for range lockFailures {
			_, _, _ = st.Attempt(func() bool { return false })
		}
		if _, locked := st.Locked(); !locked {
			t.Fatal("not locked")
		}
		c.Advance(16 * time.Minute) // the lock ends
	}
	lock() // 0:00 alert
	lock() // 0:16 counted
	lock() // 0:32 counted
	if len(got) != 1 || got[0] != 0 {
		t.Fatalf("alerts within the hour = %v, want one with 0 missed", got)
	}
	c.Advance(30 * time.Minute)
	lock() // 1:18 alert, standing for the two in between
	if len(got) != 2 || got[1] != 2 {
		t.Fatalf("alerts = %v, want a second one counting 2 missed lockouts", got)
	}
}
