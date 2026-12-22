package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
)

// vauth is a minimal virtual platform authenticator: one ES256 key, "none"
// attestation, user presence and verification always set.
type vauth struct {
	key    *ecdsa.PrivateKey
	credID []byte
	user   []byte
	count  uint32
	origin string
}

func newVAuth(t *testing.T) *vauth {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return &vauth{key: k, credID: id, origin: "https://" + testHost}
}

var b64 = base64.RawURLEncoding

func (v *vauth) authData(rpID string, attested bool) []byte {
	h := sha256.Sum256([]byte(rpID))
	flags := byte(0x01 | 0x04) // UP | UV
	if attested {
		flags |= 0x40 // AT
	}
	v.count++
	out := append([]byte{}, h[:]...)
	out = append(out, flags)
	out = binary.BigEndian.AppendUint32(out, v.count)
	if attested {
		out = append(out, make([]byte, 16)...) // AAGUID
		out = binary.BigEndian.AppendUint16(out, uint16(len(v.credID)))
		out = append(out, v.credID...)
		x := v.key.X.FillBytes(make([]byte, 32))
		y := v.key.Y.FillBytes(make([]byte, 32))
		cose, err := webauthncbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})
		if err != nil {
			panic(err)
		}
		out = append(out, cose...)
	}
	return out
}

func clientData(typ, challenge, origin string) []byte {
	b, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": origin, "crossOrigin": false})
	return b
}

// create answers navigator.credentials.create() options.
func (v *vauth) create(t *testing.T, opts []byte) string {
	t.Helper()
	var o struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
			RP        struct {
				ID string `json:"id"`
			} `json:"rp"`
			User struct {
				ID string `json:"id"`
			} `json:"user"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(opts, &o); err != nil {
		t.Fatalf("creation options %s: %v", opts, err)
	}
	if o.PublicKey.RP.ID != testHost {
		t.Fatalf("rp.id = %q, want %q", o.PublicKey.RP.ID, testHost)
	}
	u, err := b64.DecodeString(o.PublicKey.User.ID)
	if err != nil {
		t.Fatal(err)
	}
	v.user = u
	att, err := webauthncbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": v.authData(o.PublicKey.RP.ID, true)})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{
		"id": b64.EncodeToString(v.credID), "rawId": b64.EncodeToString(v.credID), "type": "public-key",
		"authenticatorAttachment": "platform", "clientExtensionResults": map[string]any{},
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(clientData("webauthn.create", o.PublicKey.Challenge, v.origin)),
			"attestationObject": b64.EncodeToString(att),
			"transports":        []string{"internal"},
		},
	})
	return string(b)
}

// get answers navigator.credentials.get() options, signing with signer.
func (v *vauth) get(t *testing.T, opts []byte, signer *ecdsa.PrivateKey) string {
	t.Helper()
	var o struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
			RPID      string `json:"rpId"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(opts, &o); err != nil {
		t.Fatalf("request options %s: %v", opts, err)
	}
	if o.PublicKey.RPID != testHost {
		t.Fatalf("rpId = %q", o.PublicKey.RPID)
	}
	ad := v.authData(o.PublicKey.RPID, false)
	cd := clientData("webauthn.get", o.PublicKey.Challenge, v.origin)
	h := sha256.Sum256(cd)
	digest := sha256.Sum256(append(append([]byte{}, ad...), h[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, signer, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{
		"id": b64.EncodeToString(v.credID), "rawId": b64.EncodeToString(v.credID), "type": "public-key",
		"authenticatorAttachment": "platform", "clientExtensionResults": map[string]any{},
		"response": map[string]any{
			"clientDataJSON":    b64.EncodeToString(cd),
			"authenticatorData": b64.EncodeToString(ad),
			"signature":         b64.EncodeToString(sig),
			"userHandle":        b64.EncodeToString(v.user),
		},
	})
	return string(b)
}

func TestPasskeyRoundTrip(t *testing.T) {
	s := newStack(t)
	enrollURL, err := s.st.BeginEnroll()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(enrollURL)
	base := u.Path
	tok := s.userToken(t)

	// The enrolment page is served behind Access, without a session.
	rec := s.do(t, "GET", base, "", tok, "")
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("enrol page %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec := s.do(t, "GET", "/auth/enroll/wrong-token", "", tok, ""); rec.Code != 404 {
		t.Fatalf("enrol page with wrong token: %d", rec.Code)
	}

	// Register the first passkey through the enrolment URL.
	v := newVAuth(t)
	rec = s.do(t, "POST", base+"/begin", `{"name":"Touch ID"}`, tok, "")
	if rec.Code != 200 {
		t.Fatalf("enrol begin %d %s", rec.Code, rec.Body)
	}
	rec = s.do(t, "POST", base+"/finish", v.create(t, rec.Body.Bytes()), tok, "")
	if rec.Code != 200 {
		t.Fatalf("enrol finish %d %s", rec.Code, rec.Body)
	}
	var enrolled struct {
		OK   bool `json:"ok"`
		TOTP *struct {
			Secret string `json:"secret"`
			URI    string `json:"uri"`
		} `json:"totp"`
		Recovery []string `json:"recovery_codes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &enrolled); err != nil || !enrolled.OK || enrolled.TOTP == nil || len(enrolled.Recovery) != 10 {
		t.Fatalf("enrol result %s (%v)", rec.Body, err)
	}
	if rec.Header().Get("Set-Cookie") == "" {
		t.Fatal("enrolment did not start a session")
	}
	// The enrolment token is spent.
	if rec := s.do(t, "POST", base+"/begin", `{}`, tok, ""); rec.Code != 404 {
		t.Fatalf("second enrol begin: %d, want 404", rec.Code)
	}

	// Log in with the passkey.
	rec = s.do(t, "POST", "/auth/passkey/begin", `{}`, tok, "")
	if rec.Code != 200 {
		t.Fatalf("login begin %d %s", rec.Code, rec.Body)
	}
	ticket := ticketOf(rec)
	assertion := v.get(t, rec.Body.Bytes(), v.key)
	rec = s.doWith(t, "POST", "/auth/passkey/finish", assertion, tok, ticket)
	if rec.Code != 200 {
		t.Fatalf("login finish %d %s", rec.Code, rec.Body)
	}
	var ck *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == SessionCookieName {
			ck = c
		}
	}
	if ck == nil {
		t.Fatal("login set no session cookie")
	}
	rec = s.do(t, "GET", "/auth/me", "", tok, ck.Value)
	var me struct {
		User     *struct{ Email string } `json:"user"`
		Passkeys []struct {
			ID       string  `json:"id"`
			Name     string  `json:"name"`
			Created  string  `json:"created"`
			LastUsed *string `json:"last_used"`
		} `json:"passkeys"`
		TOTP         bool `json:"totp"`
		RecoveryLeft int  `json:"recovery_left"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if me.User == nil || len(me.Passkeys) != 1 || me.Passkeys[0].Name != "Touch ID" || me.Passkeys[0].LastUsed == nil || !me.TOTP || me.RecoveryLeft != 10 {
		t.Fatalf("me = %s", rec.Body)
	}

	// Replaying the same assertion fails: the challenge is spent.
	if rec := s.doWith(t, "POST", "/auth/passkey/finish", assertion, tok, ticket); rec.Code != 401 {
		t.Fatalf("replayed assertion: %d %s", rec.Code, rec.Body)
	}
	// A signature from another key fails and counts as a failure.
	rec = s.do(t, "POST", "/auth/passkey/begin", `{}`, tok, "")
	other := newVAuth(t)
	if rec := s.doWith(t, "POST", "/auth/passkey/finish", v.get(t, rec.Body.Bytes(), other.key), tok, ticketOf(rec)); rec.Code != 401 {
		t.Fatalf("wrong key: %d %s", rec.Code, rec.Body)
	}
	var fails int
	_ = s.st.DB.QueryRow(`SELECT count(*) FROM auth_failures`).Scan(&fails)
	if fails != 2 {
		t.Fatalf("failures recorded = %d, want 2", fails)
	}

	// A second passkey is added from a logged-in session and can be removed.
	v2 := newVAuth(t)
	rec = s.do(t, "POST", "/auth/passkey/register/begin", `{"name":"iPhone"}`, tok, ck.Value)
	if rec.Code != 200 {
		t.Fatalf("register begin %d %s", rec.Code, rec.Body)
	}
	if rec := s.do(t, "POST", "/auth/passkey/register/finish", v2.create(t, rec.Body.Bytes()), tok, ck.Value); rec.Code != 200 {
		t.Fatalf("register finish %d %s", rec.Code, rec.Body)
	}
	if rec := s.do(t, "POST", "/auth/passkey/register/begin", `{}`, tok, ""); rec.Code != 401 {
		t.Fatalf("register without session: %d", rec.Code)
	}
	ps, err := s.st.Passkeys()
	if err != nil || len(ps) != 2 {
		t.Fatalf("passkeys = %d, %v", len(ps), err)
	}
	if rec := s.do(t, "POST", "/auth/passkey/"+ps[1].ID+"/remove", `{}`, tok, ck.Value); rec.Code != 200 {
		t.Fatalf("remove %d %s", rec.Code, rec.Body)
	}
	ps, _ = s.st.Passkeys()
	if len(ps) != 1 || ps[0].Name != "Touch ID" {
		t.Fatalf("passkeys after remove = %+v", ps)
	}
	if rec := s.do(t, "POST", "/auth/passkey/nope/remove", `{}`, tok, ck.Value); rec.Code != 404 {
		t.Fatalf("remove unknown: %d", rec.Code)
	}
	// The last passkey stays, TOTP or not (TestLastPasskeyIsKept).
	if rec := s.do(t, "POST", "/auth/passkey/"+ps[0].ID+"/remove", `{}`, tok, ck.Value); rec.Code != 409 {
		t.Fatalf("remove last passkey: %d %s", rec.Code, rec.Body)
	}
}
