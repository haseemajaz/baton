package auth

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAccessVerify(t *testing.T) {
	c := newClock()
	j := newFakeJWKS()
	j.set("k1", &testKey(t, 0).PublicKey)
	now := c.Now()
	mod := func(f func(m map[string]any)) map[string]any {
		m := userClaims(now)
		f(m)
		return m
	}
	cases := []struct {
		name    string
		token   func() string
		want    Identity
		wantErr bool
	}{
		{"valid email", func() string { return signJWT(t, testKey(t, 0), "k1", "RS256", userClaims(now)) }, Identity{Email: testEmail}, false},
		{"email case-insensitive", func() string {
			return signJWT(t, testKey(t, 0), "k1", "RS256", mod(func(m map[string]any) { m["email"] = "Owner@Example.com" }))
		}, Identity{Email: testEmail}, false},
		{"aud as string", func() string {
			return signJWT(t, testKey(t, 0), "k1", "RS256", mod(func(m map[string]any) { m["aud"] = testAud }))
		}, Identity{Email: testEmail}, false},
		{"valid service", func() string { return signJWT(t, testKey(t, 0), "k1", "RS256", serviceClaims(now)) }, Identity{Service: true}, false},
		{"missing", func() string { return "" }, Identity{}, true},
		{"garbage", func() string { return "a.b.c" }, Identity{}, true},
		{"two parts", func() string { return "a.b" }, Identity{}, true},
		{"bad signature", func() string { return signJWT(t, testKey(t, 1), "k1", "RS256", userClaims(now)) }, Identity{}, true},
		{"alg none", func() string {
			tok := signJWT(t, testKey(t, 0), "k1", "none", userClaims(now))
			return tok[:strings.LastIndex(tok, ".")+1]
		}, Identity{}, true},
		{"alg HS256", func() string { return signJWT(t, testKey(t, 0), "k1", "HS256", userClaims(now)) }, Identity{}, true},
		{"wrong aud", func() string {
			return signJWT(t, testKey(t, 0), "k1", "RS256", mod(func(m map[string]any) { m["aud"] = []string{"other"} }))
		}, Identity{}, true},
		{"expired", func() string {
			return signJWT(t, testKey(t, 0), "k1", "RS256", mod(func(m map[string]any) { m["exp"] = now.Add(-5 * time.Minute).Unix() }))
		}, Identity{}, true},
		{"missing exp", func() string {
			return signJWT(t, testKey(t, 0), "k1", "RS256", mod(func(m map[string]any) { delete(m, "exp") }))
		}, Identity{}, true},
		{"not yet valid", func() string {
			return signJWT(t, testKey(t, 0), "k1", "RS256", mod(func(m map[string]any) { m["nbf"] = now.Add(5 * time.Minute).Unix() }))
		}, Identity{}, true},
		{"wrong issuer", func() string {
			return signJWT(t, testKey(t, 0), "k1", "RS256", mod(func(m map[string]any) { m["iss"] = "https://evil.cloudflareaccess.com" }))
		}, Identity{}, true},
		{"wrong email", func() string {
			return signJWT(t, testKey(t, 0), "k1", "RS256", mod(func(m map[string]any) { m["email"] = "eve@example.com" }))
		}, Identity{}, true},
		{"wrong service client", func() string {
			m := serviceClaims(now)
			m["common_name"] = "other.access"
			return signJWT(t, testKey(t, 0), "k1", "RS256", m)
		}, Identity{}, true},
		{"no email no common_name", func() string {
			return signJWT(t, testKey(t, 0), "k1", "RS256", mod(func(m map[string]any) { delete(m, "email") }))
		}, Identity{}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newAccess(j, c)
			r := httptest.NewRequest("GET", "/", nil)
			if tok := tc.token(); tok != "" {
				r.Header.Set(AccessHeader, tok)
			}
			got, err := a.Verify(r)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("identity = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestAccessServiceNeedsConfiguredClient(t *testing.T) {
	c := newClock()
	j := newFakeJWKS()
	j.set("k1", &testKey(t, 0).PublicKey)
	a := newAccess(j, c)
	a.ServiceClientID = ""
	m := serviceClaims(c.Now())
	m["common_name"] = ""
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set(AccessHeader, signJWT(t, testKey(t, 0), "k1", "RS256", m))
	if _, err := a.Verify(r); err == nil {
		t.Fatal("an empty common_name matched an unset ServiceClientID")
	}
	// No service token configured (server.access_service_client_id unset):
	// every service identity is refused, whatever its common_name.
	for _, cn := range []string{testClientID, "anything.access"} {
		m := serviceClaims(c.Now())
		m["common_name"] = cn
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set(AccessHeader, signJWT(t, testKey(t, 0), "k1", "RS256", m))
		if id, err := a.Verify(r); err == nil {
			t.Fatalf("service token %q accepted with no ServiceClientID: %+v", cn, id)
		}
	}
}

func TestAccessErrorsCarryNoToken(t *testing.T) {
	c := newClock()
	j := newFakeJWKS()
	j.set("k1", &testKey(t, 0).PublicKey)
	a := newAccess(j, c)
	tok := signJWT(t, testKey(t, 1), "k1", "RS256", userClaims(c.Now()))
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set(AccessHeader, tok)
	_, err := a.Verify(r)
	if err == nil {
		t.Fatal("bad signature accepted")
	}
	sig := tok[strings.LastIndex(tok, ".")+1:]
	if strings.Contains(err.Error(), sig[:16]) || strings.Contains(err.Error(), tok[:20]) {
		t.Fatalf("error leaks the token: %v", err)
	}
}

func TestJWKSRotation(t *testing.T) {
	c := newClock()
	j := newFakeJWKS()
	j.set("k1", &testKey(t, 0).PublicKey)
	a := newAccess(j, c)
	verify := func(key int, kid string) error {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set(AccessHeader, signJWT(t, testKey(t, key), kid, "RS256", userClaims(c.Now())))
		_, err := a.Verify(r)
		return err
	}
	if err := verify(0, "k1"); err != nil {
		t.Fatal(err)
	}
	if err := verify(0, "k1"); err != nil {
		t.Fatal(err)
	}
	if n := j.fetches.Load(); n != 1 {
		t.Fatalf("fetches after two verifies = %d, want 1 (cached)", n)
	}
	// Cloudflare rotates: k2 appears. The unknown kid triggers exactly one refetch.
	j.set("k2", &testKey(t, 1).PublicKey)
	c.Advance(2 * time.Minute)
	if err := verify(1, "k2"); err != nil {
		t.Fatalf("rotated key: %v", err)
	}
	if n := j.fetches.Load(); n != 2 {
		t.Fatalf("fetches after rotation = %d, want 2", n)
	}
	// A forged unknown kid right after must not cause another fetch.
	if err := verify(2, "k3"); err == nil {
		t.Fatal("unknown kid accepted")
	}
	if n := j.fetches.Load(); n != 2 {
		t.Fatalf("fetches after forged kid = %d, want 2 (refetch is rate-limited)", n)
	}
	// The cache expires after an hour.
	c.Advance(61 * time.Minute)
	if err := verify(0, "k1"); err != nil {
		t.Fatal(err)
	}
	if n := j.fetches.Load(); n != 3 {
		t.Fatalf("fetches after an hour = %d, want 3", n)
	}
}

// TestAccessEmailASCIIOnly: the email match is an ASCII case-insensitive
// compare; Unicode folding (Kelvin sign to k, long s to s) never matches and
// a non-ASCII email is refused outright.
func TestAccessEmailASCIIOnly(t *testing.T) {
	c := newClock()
	j := newFakeJWKS()
	j.set("k1", &testKey(t, 0).PublicKey)
	cases := []struct {
		allowed, email string
		ok             bool
	}{
		{"ks@example.com", "KS@Example.COM", true},
		{"ks@example.com", "\u212a\u017f@example.com", false},
		{"ks@example.com", "ks@exampl\u00e9.com", false},
		{"k\u00e9@example.com", "k\u00e9@example.com", false},
		{"k\u00e9@example.com", "K\u00c9@example.com", false},
	}
	for _, tc := range cases {
		a := newAccess(j, c)
		a.Allowed = tc.allowed
		m := userClaims(c.Now())
		m["email"] = tc.email
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set(AccessHeader, signJWT(t, testKey(t, 0), "k1", "RS256", m))
		id, err := a.Verify(r)
		if tc.ok != (err == nil) {
			t.Errorf("allowed %q, email %q: identity %+v, err %v; want ok %v", tc.allowed, tc.email, id, err, tc.ok)
		}
	}
}
