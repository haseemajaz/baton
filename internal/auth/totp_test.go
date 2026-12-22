package auth

import (
	"encoding/base32"
	"strings"
	"testing"
	"time"

	"baton/internal/credentials"
)

func TestTOTPWindowAndReplay(t *testing.T) {
	// RFC 6238 appendix B, SHA-1, 8 digits.
	seed := []byte("12345678901234567890")
	vectors := []struct {
		unix int64
		want string
	}{
		{59, "94287082"},
		{1111111109, "07081804"},
		{1111111111, "14050471"},
		{1234567890, "89005924"},
		{2000000000, "69279037"},
		{20000000000, "65353130"},
	}
	for _, v := range vectors {
		if got := totpAt(seed, time.Unix(v.unix, 0), 8); got != v.want {
			t.Errorf("totp(%d) = %s, want %s", v.unix, got, v.want)
		}
	}

	c := newClock()
	st := newStore(t, c)
	bare := &Store{DB: st.DB, Creds: credentials.NewMemory(), Now: c.Now}
	if bare.VerifyTOTP("123456") {
		t.Fatal("verified without a secret")
	}
	if _, err := bare.TOTPSecret(); err == nil {
		t.Fatal("TOTPSecret without a secret did not fail")
	}
	secret, err := st.TOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	again, err := st.TOTPSecret()
	if err != nil || again != secret {
		t.Fatalf("TOTPSecret is not stable: %v", err)
	}
	if stored, _ := st.Creds.Get("totp"); stored != secret {
		t.Fatal("secret is not kept in credential totp")
	}
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil || len(raw) < 20 {
		t.Fatalf("secret %q is not 160+ bit base32: %v", secret, err)
	}
	code := func(d time.Duration) string { return totpAt(raw, c.Now().Add(d), 6) }

	cases := []struct {
		name string
		code string
		want bool
	}{
		{"empty", "", false},
		{"letters", "abcdef", false},
		{"too short", code(0)[:5], false},
		{"two steps back", code(-60 * time.Second), false},
		{"two steps ahead", code(60 * time.Second), false},
		{"previous step", code(-30 * time.Second), true},
		{"previous step replayed", code(-30 * time.Second), false},
		{"current step", code(0), true},
		{"current step replayed", code(0), false},
		{"older step after newer accepted", code(-30 * time.Second), false},
		{"next step", code(30 * time.Second), true},
		{"next step replayed", code(30 * time.Second), false},
	}
	for _, tc := range cases {
		if got := st.VerifyTOTP(tc.code); got != tc.want {
			t.Errorf("%s: VerifyTOTP = %v, want %v", tc.name, got, tc.want)
		}
	}
	// Two steps later the following code is fresh again.
	c.Advance(90 * time.Second)
	if !st.VerifyTOTP(code(0)) {
		t.Fatal("fresh code after time passed refused")
	}

	uri := TOTPURI(secret, testEmail, "Baton")
	if !strings.HasPrefix(uri, "otpauth://totp/Baton:") || !strings.Contains(uri, "secret="+secret) || !strings.Contains(uri, "issuer=Baton") {
		t.Fatalf("uri = %s", uri)
	}

	fresh, err := st.ResetTOTP()
	if err != nil || fresh == secret {
		t.Fatalf("ResetTOTP did not change the secret: %v", err)
	}
}

func TestRecoveryCodeSingleUse(t *testing.T) {
	c := newClock()
	st := newStore(t, c)
	codes, err := st.RecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != 10 {
		t.Fatalf("got %d codes, want 10", len(codes))
	}
	seen := map[string]bool{}
	for _, cd := range codes {
		if seen[cd] || len(strings.ReplaceAll(cd, "-", "")) < 10 {
			t.Fatalf("weak or duplicate code %q", cd)
		}
		seen[cd] = true
	}
	if !st.Creds.Has("pepper") {
		t.Fatal("pepper not stored in credential pepper")
	}
	rows, err := st.DB.Query(`SELECT hash FROM auth_recovery`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			t.Fatal(err)
		}
		for _, cd := range codes {
			if strings.Contains(h, cd) || strings.Contains(h, strings.ReplaceAll(cd, "-", "")) {
				t.Fatal("plaintext recovery code in the database")
			}
		}
	}
	_ = rows.Close()

	cases := []struct {
		name string
		code string
		want bool
	}{
		{"unknown", "AAAAA-AAAAA", false},
		{"empty", "", false},
		{"first", codes[0], true},
		{"first again", codes[0], false},
		{"second lowercase with spaces", " " + strings.ToLower(codes[1]) + " ", true},
		{"second again", codes[1], false},
	}
	for _, tc := range cases {
		if got := st.UseRecovery(tc.code); got != tc.want {
			t.Errorf("%s: UseRecovery = %v, want %v", tc.name, got, tc.want)
		}
	}
	if n, err := st.RecoveryLeft(); err != nil || n != 8 {
		t.Fatalf("RecoveryLeft = %d, %v; want 8", n, err)
	}
	fresh, err := st.RecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}
	if st.UseRecovery(codes[2]) {
		t.Fatal("an old code still works after regeneration")
	}
	if !st.UseRecovery(fresh[0]) {
		t.Fatal("a regenerated code does not work")
	}
}

// TestTOTPReplayDurable: a code accepted once stays spent when the process
// restarts (a new Store on the same database), so a code seen by an
// observer cannot be replayed after a restart within its window.
func TestTOTPReplayDurable(t *testing.T) {
	c := newClock()
	st := newStore(t, c)
	secret, err := st.TOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	now := totpAt(raw, c.Now(), 6)
	if !st.VerifyTOTP(now) {
		t.Fatal("fresh code refused")
	}
	restarted := &Store{DB: st.DB, Creds: st.Creds, Now: c.Now, PublicHost: testHost}
	if restarted.VerifyTOTP(now) {
		t.Fatal("the same code was accepted again after a restart")
	}
	if restarted.VerifyTOTP(totpAt(raw, c.Now().Add(-30*time.Second), 6)) {
		t.Fatal("an older step was accepted after a restart")
	}
	if !restarted.VerifyTOTP(totpAt(raw, c.Now().Add(30*time.Second), 6)) {
		t.Fatal("the next step must still work after a restart")
	}
}
