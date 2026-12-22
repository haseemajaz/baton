// Package auth is the server role's login: Cloudflare Access verification on
// every request, then a Baton session opened with a passkey (WebAuthn) or a
// TOTP / recovery code. Secrets live in a credentials.Store, never in SQLite,
// logs or error messages; the database holds only hashes.
package auth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// AccessHeader carries the Cloudflare Access JWT on every proxied request.
const AccessHeader = "Cf-Access-Jwt-Assertion"

const (
	jwksTTL        = time.Hour
	jwksMinRefetch = time.Minute
	jwksTimeout    = 10 * time.Second
	clockSkew      = 30 * time.Second
	maxTokenLen    = 16 << 10
)

// ErrNoAccess is wrapped by every Verify failure. Messages never contain the
// token or any part of it.
var ErrNoAccess = errors.New("cloudflare access")

// Identity is who Cloudflare Access let through: The owner's email identity, or
// the satellite's service token.
type Identity struct {
	Email   string
	Service bool
	// LoginMethod is how the browser session signed in (MethodPasskey...);
	// set by Middleware on browser routes, "" elsewhere.
	LoginMethod string
	// PasskeyAt is the session's latest passkey assertion (zero for none); set with LoginMethod.
	PasskeyAt time.Time
}

// PasskeyFresh reports that the session has a passkey assertion from the last StepUpWindow.
func (i Identity) PasskeyFresh(now time.Time) bool {
	return Session{PasskeyAt: i.PasskeyAt}.Fresh(now)
}

// Access verifies the Cloudflare Access JWT (RS256) against the team's JWKS.
// Use it by pointer: it caches the keys.
type Access struct {
	Team            string // <Team>.cloudflareaccess.com
	Aud             string // the Access application's AUD tag
	Allowed         string // the one email allowed
	ServiceClientID string // the satellite service token's client ID ("" = none)
	HTTP            *http.Client
	Now             func() time.Time

	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time
	triedAt   time.Time
}

func (a *Access) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Access) issuer() string { return "https://" + a.Team + ".cloudflareaccess.com" }

func (a *Access) certsURL() string { return a.issuer() + "/cdn-cgi/access/certs" }

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

type jwtClaims struct {
	Aud        audience `json:"aud"`
	Email      string   `json:"email"`
	CommonName string   `json:"common_name"`
	Iss        string   `json:"iss"`
	Exp        *int64   `json:"exp"`
	Nbf        *int64   `json:"nbf"`
}

// audience accepts the JWT "aud" as a string or a list of strings.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*a = audience{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return errors.New("aud is neither a string nor a list")
	}
	*a = many
	return nil
}

func deny(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrNoAccess, fmt.Sprintf(format, args...))
}

// Verify checks the request's Access JWT: RS256 only, signature against the
// team's JWKS, aud, iss, exp and nbf, and then the identity: the allowed
// email, or a service token whose common_name is ServiceClientID.
func (a *Access) Verify(r *http.Request) (Identity, error) {
	tok := r.Header.Get(AccessHeader)
	if tok == "" {
		return Identity{}, deny("no assertion")
	}
	if len(tok) > maxTokenLen {
		return Identity{}, deny("assertion too large")
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return Identity{}, deny("malformed assertion")
	}
	var h jwtHeader
	if err := decodeSegment(parts[0], &h); err != nil {
		return Identity{}, deny("malformed header")
	}
	if h.Alg != "RS256" {
		return Identity{}, deny("algorithm not allowed")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) == 0 {
		return Identity{}, deny("malformed signature")
	}
	key, err := a.key(r.Context(), h.Kid)
	if err != nil {
		return Identity{}, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig); err != nil {
		return Identity{}, deny("bad signature")
	}
	var c jwtClaims
	if err := decodeSegment(parts[1], &c); err != nil {
		return Identity{}, deny("malformed claims")
	}
	now := a.now()
	switch {
	case !containsAud(c.Aud, a.Aud):
		return Identity{}, deny("wrong audience")
	case c.Iss != a.issuer():
		return Identity{}, deny("wrong issuer")
	case c.Exp == nil || now.After(time.Unix(*c.Exp, 0).Add(clockSkew)):
		return Identity{}, deny("expired")
	case c.Nbf != nil && now.Add(clockSkew).Before(time.Unix(*c.Nbf, 0)):
		return Identity{}, deny("not yet valid")
	}
	if c.Email != "" {
		want, ok := asciiLower(a.Allowed)
		got, ok2 := asciiLower(c.Email)
		if !ok || !ok2 || want == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			return Identity{}, deny("email not allowed")
		}
		return Identity{Email: want}, nil
	}
	if a.ServiceClientID != "" && c.CommonName != "" &&
		subtle.ConstantTimeCompare([]byte(c.CommonName), []byte(a.ServiceClientID)) == 1 {
		return Identity{Service: true}, nil
	}
	return Identity{}, deny("identity not allowed")
}

func containsAud(list audience, want string) bool {
	if want == "" {
		return false
	}
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func decodeSegment(seg string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// key returns the public key for kid. The key set is cached for an hour; an
// unknown kid triggers a refetch, at most once a minute, so forged kids
// cannot turn into a stream of requests to Cloudflare.
func (a *Access) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	fresh := a.keys != nil && now.Sub(a.fetchedAt) < jwksTTL
	if fresh {
		if k, ok := a.keys[kid]; ok {
			return k, nil
		}
	}
	// A successful fetch makes the set fresh, so a recent attempt here means
	// either an unknown kid right after a fetch or a fetch that just failed:
	// fail closed until the minute is over.
	if !a.triedAt.IsZero() && now.Sub(a.triedAt) < jwksMinRefetch {
		return nil, deny("unknown key id")
	}
	a.triedAt = now
	keys, err := a.fetch(ctx)
	if err != nil {
		return nil, err
	}
	a.keys, a.fetchedAt = keys, now
	if k, ok := a.keys[kid]; ok {
		return k, nil
	}
	return nil, deny("unknown key id")
}

func (a *Access) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, jwksTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.certsURL(), nil)
	if err != nil {
		return nil, deny("certs request: %v", err)
	}
	hc := a.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: jwksTimeout}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, deny("fetch certs: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, deny("fetch certs: HTTP %d", resp.StatusCode)
	}
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set); err != nil {
		return nil, deny("parse certs: %v", err)
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" || k.Kid == "" {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		pk := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		if pk.N.BitLen() < 2048 {
			continue
		}
		keys[k.Kid] = pk
	}
	if len(keys) == 0 {
		return nil, deny("certs hold no usable RSA key")
	}
	return keys, nil
}

// asciiLower trims s and lowercases ASCII letters; ok is false when s has a
// non-ASCII byte. Emails are compared this way only: Unicode case folding
// would let "\u212a" (Kelvin sign) stand in for "k".
func asciiLower(s string) (string, bool) {
	s = strings.TrimSpace(s)
	b := []byte(s)
	for i, c := range b {
		if c >= 0x80 {
			return "", false
		}
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b), true
}
