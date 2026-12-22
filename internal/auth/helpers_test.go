package auth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"baton/internal/credentials"
	"baton/internal/state"
)

const (
	testTeam     = "team"
	testAud      = "aud-123"
	testEmail    = "owner@example.com"
	testClientID = "client-abc.access"
	testHost     = "baton.example.com"
	testIssuer   = "https://team.cloudflareaccess.com"
	testCertsURL = "https://team.cloudflareaccess.com/cdn-cgi/access/certs"
)

// clock is a settable time source shared by Access and Store in tests.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

var (
	keyOnce sync.Once
	keys    [3]*rsa.PrivateKey
)

// testKey returns one of three RSA keys generated once per test binary.
func testKey(t *testing.T, i int) *rsa.PrivateKey {
	t.Helper()
	keyOnce.Do(func() {
		for j := range keys {
			k, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				panic(err)
			}
			keys[j] = k
		}
	})
	return keys[i]
}

// fakeJWKS serves the team's certs endpoint as an http.RoundTripper, so the
// Access verifier never touches the network.
type fakeJWKS struct {
	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	fetches atomic.Int32
}

func newFakeJWKS() *fakeJWKS { return &fakeJWKS{keys: map[string]*rsa.PublicKey{}} }

func (f *fakeJWKS) set(kid string, k *rsa.PublicKey) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys[kid] = k
}

func (f *fakeJWKS) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.String() != testCertsURL {
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: r}, nil
	}
	f.fetches.Add(1)
	f.mu.Lock()
	var out struct {
		Keys []map[string]string `json:"keys"`
	}
	for kid, k := range f.keys {
		out.Keys = append(out.Keys, map[string]string{
			"kid": kid, "kty": "RSA", "alg": "RS256", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(k.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.E)).Bytes()),
		})
	}
	f.mu.Unlock()
	b, _ := json.Marshal(out)
	return &http.Response{
		StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(b))),
		Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
	}, nil
}

func newAccess(j *fakeJWKS, c *clock) *Access {
	return &Access{
		Team: testTeam, Aud: testAud, Allowed: testEmail, ServiceClientID: testClientID,
		HTTP: &http.Client{Transport: j}, Now: c.Now,
	}
}

// userClaims are valid claims for the owner's email identity at time now.
func userClaims(now time.Time) map[string]any {
	return map[string]any{
		"aud": []string{testAud}, "email": testEmail, "iss": testIssuer, "type": "app",
		"sub": "user-1", "iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	}
}

// serviceClaims are valid claims for the satellite's service token.
func serviceClaims(now time.Time) map[string]any {
	return map[string]any{
		"aud": []string{testAud}, "common_name": testClientID, "iss": testIssuer, "type": "app",
		"sub": "", "iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	}
}

// signJWT builds a compact JWS signed with RS256 by key (alg is put in the
// header as given, to test algorithm confusion).
func signJWT(t *testing.T, key *rsa.PrivateKey, kid, alg string, claims map[string]any) string {
	t.Helper()
	h, _ := json.Marshal(map[string]string{"alg": alg, "kid": kid, "typ": "JWT"})
	c, _ := json.Marshal(claims)
	input := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func newStore(t *testing.T, c *clock) *Store {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st := &Store{DB: db, Creds: credentials.NewMemory(), Now: c.Now, PublicHost: testHost}
	// `baton auth enroll` creates the secrets before serve ever needs them.
	if _, err := st.InitSecrets(); err != nil {
		t.Fatal(err)
	}
	return st
}
