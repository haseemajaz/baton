package auth

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

const (
	ceremonyTTL     = 5 * time.Minute
	maxCeremonies   = 32
	maxPasskeyName  = 60
	maxCeremonyBody = 64 << 10
)

// userHandle is the WebAuthn user handle of the one Baton user.
var userHandle = []byte("baton-owner")

// ErrPasskey is returned for any failed passkey ceremony; details stay out
// of the message.
var ErrPasskey = errors.New("passkey verification failed")

type ceremonyKind int

const (
	// ceremonyRegister adds a passkey (bound to an enrolment token or made from a session). A login is not a
	// ceremonyKind: its state travels in the browser's ticket cookie (LoginTicketCookieName).
	ceremonyRegister ceremonyKind = iota + 1
	// ceremonyStepUp is a passkey assertion made for one signed-in session (its hash is in
	// ceremony.session); a login ceremony can never finish a step-up and the other way round.
	ceremonyStepUp
)

// ceremony is a begun registration or step-up. Such ceremonies are kept in
// memory (a login is not: see LoginTicketCookieName) and keyed by their challenge, which the browser echoes in clientDataJSON, so
// begin and finish correlate without any client-side id. Each is used once.
// enroll is the hash of the enrolment token it was begun with ("" = none).
type ceremony struct {
	kind   ceremonyKind
	data   webauthn.SessionData
	enroll string
	name   string
	// session is the hash of the session cookie a step-up ceremony was begun in.
	session string
	expires time.Time
}

// Passkey is a registered passkey as listed to the UI.
type Passkey struct {
	ID       string
	Name     string
	Created  time.Time
	LastUsed time.Time // zero when never used
}

type owner struct{ creds []webauthn.Credential }

func (o owner) WebAuthnID() []byte                         { return userHandle }
func (o owner) WebAuthnName() string                       { return "baton" }
func (o owner) WebAuthnDisplayName() string                { return "Baton" }
func (o owner) WebAuthnCredentials() []webauthn.Credential { return o.creds }

func (s *Store) webauthn() (*webauthn.WebAuthn, error) {
	if s.PublicHost == "" {
		return nil, errors.New("passkeys: server.public_host is not set")
	}
	t := webauthn.TimeoutConfig{Enforce: true, Timeout: ceremonyTTL, TimeoutUVD: ceremonyTTL}
	w, err := webauthn.New(&webauthn.Config{
		RPID:          s.PublicHost,
		RPDisplayName: "Baton",
		RPOrigins:     []string{"https://" + s.PublicHost},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementRequired,
			UserVerification: protocol.VerificationRequired,
		},
		AttestationPreference: protocol.PreferNoAttestation,
		Timeouts:              webauthn.TimeoutsConfig{Login: t, Registration: t},
	})
	if err != nil {
		return nil, fmt.Errorf("passkeys: %w", err)
	}
	return w, nil
}

func (s *Store) credentials() ([]webauthn.Credential, error) {
	rows, err := s.DB.Query(`SELECT credential FROM auth_passkeys ORDER BY created, rowid`)
	if err != nil {
		return nil, fmt.Errorf("passkeys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []webauthn.Credential
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("passkeys: %w", err)
		}
		var c webauthn.Credential
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			return nil, fmt.Errorf("passkeys: stored credential: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Passkeys lists the registered passkeys, oldest first.
func (s *Store) Passkeys() ([]Passkey, error) {
	rows, err := s.DB.Query(`SELECT id, name, created, last_used FROM auth_passkeys ORDER BY created, rowid`)
	if err != nil {
		return nil, fmt.Errorf("passkeys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Passkey
	for rows.Next() {
		var p Passkey
		var name sql.NullString
		var created, used sql.NullInt64
		if err := rows.Scan(&p.ID, &name, &created, &used); err != nil {
			return nil, fmt.Errorf("passkeys: %w", err)
		}
		p.Name = name.String
		p.Created = time.Unix(created.Int64, 0)
		if used.Valid && used.Int64 > 0 {
			p.LastUsed = time.Unix(used.Int64, 0)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ErrLastFactor refuses removing the last passkey, in either identity mode.
var ErrLastFactor = errors.New("this is the last passkey: add another one first")

// RemovePasskey deletes a passkey by ID; false when there is none. The last
// passkey is kept while no TOTP secret is set, and always in passkey mode (ErrLastFactor).
func (s *Store) RemovePasskey(id string) (bool, error) {
	var n int
	if err := s.DB.QueryRow(`SELECT count(*) FROM auth_passkeys`).Scan(&n); err != nil {
		return false, fmt.Errorf("remove passkey: %w", err)
	}
	var exists int
	if err := s.DB.QueryRow(`SELECT count(*) FROM auth_passkeys WHERE id = ?`, id).Scan(&exists); err != nil {
		return false, fmt.Errorf("remove passkey: %w", err)
	}
	if exists == 0 {
		return false, nil
	}
	var name string
	_ = s.DB.QueryRow(`SELECT name FROM auth_passkeys WHERE id = ?`, id).Scan(&name)
	if n <= 1 {
		// Adding a passkey needs a passkey session, so without one the owner could add none from the browser
		// again (TOTP or not); without Access a TOTP code does not even sign in.
		return false, ErrLastFactor
	}
	res, err := s.DB.Exec(`DELETE FROM auth_passkeys WHERE id = ?`, id)
	if err != nil {
		return false, fmt.Errorf("remove passkey: %w", err)
	}
	k, _ := res.RowsAffected()
	if k == 1 {
		s.alert("Baton passkey removed", fmt.Sprintf("Passkey %q was removed. If this was not you, sign in with another passkey and end all sessions.", name))
	}
	return k == 1, nil
}

func (s *Store) remember(c ceremony) {
	s.waMu.Lock()
	defer s.waMu.Unlock()
	now := s.now()
	if s.pending == nil {
		s.pending = map[string]ceremony{}
	}
	for k, p := range s.pending {
		if !now.Before(p.expires) {
			delete(s.pending, k)
		}
	}
	// Only ceremonies bound to a session or an enrolment token are kept here (a login keeps its state in the
	// browser's ticket cookie), so a stranger cannot fill this pool.
	if len(s.pending) >= maxCeremonies {
		var oldest string
		var at time.Time
		for k, p := range s.pending {
			if oldest == "" || p.expires.Before(at) {
				oldest, at = k, p.expires
			}
		}
		delete(s.pending, oldest)
	}
	c.expires = now.Add(ceremonyTTL)
	s.pending[c.data.Challenge] = c
}

// take removes and returns the ceremony for challenge; each is used once.
func (s *Store) take(kind ceremonyKind, challenge, enroll string) (ceremony, bool) {
	return s.takeFor(kind, challenge, enroll, "")
}

// takeFor is take for a ceremony bound to a session ("" = not bound).
func (s *Store) takeFor(kind ceremonyKind, challenge, enroll, session string) (ceremony, bool) {
	s.waMu.Lock()
	defer s.waMu.Unlock()
	c, ok := s.pending[challenge]
	if !ok {
		return ceremony{}, false
	}
	delete(s.pending, challenge)
	if c.kind != kind || c.enroll != enroll || c.session != session || !s.now().Before(c.expires) {
		return ceremony{}, false
	}
	return c, true
}

// LoginTicketCookieName is the cookie that carries a begun login ceremony (T-54 review): anyone may begin a
// login, so its state lives in the browser that began it, signed by Baton, never in a server pool a flood of
// begins could evict the owner's login from.
const LoginTicketCookieName = "__Host-baton-login"

// loginTicket is the signed content of the ticket cookie.
type loginTicket struct {
	Data    webauthn.SessionData `json:"d"`
	Expires int64                `json:"e"`
}

// ticketMAC signs a ticket with a key made for this process: a restart ends pending logins, nothing else.
func (s *Store) ticketMAC(payload []byte) []byte {
	s.waMu.Lock()
	if s.ticketKey == nil {
		s.ticketKey = make([]byte, 32)
		_, _ = rand.Read(s.ticketKey) // crypto/rand never fails on supported platforms
	}
	key := s.ticketKey
	s.waMu.Unlock()
	m := hmac.New(sha256.New, key)
	_, _ = m.Write(payload)
	return m.Sum(nil)
}

// LoginTicketCookie is the Set-Cookie for a login ticket: __Host-, Secure, HttpOnly, SameSite=Strict, 5 minutes.
func LoginTicketCookie(value string) *http.Cookie {
	return &http.Cookie{Name: LoginTicketCookieName, Value: value, Path: "/", MaxAge: int(ceremonyTTL / time.Second),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode}
}

// ClearLoginTicketCookie deletes the login ticket in the browser.
func ClearLoginTicketCookie() *http.Cookie {
	return &http.Cookie{Name: LoginTicketCookieName, Value: "", Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode}
}

// BeginPasskeyLogin starts a discoverable (passkey) login. It returns the options for navigator.credentials.get and
// the ticket cookie value FinishPasskeyLogin needs; nothing is kept on the server.
func (s *Store) BeginPasskeyLogin() (*protocol.CredentialAssertion, string, error) {
	w, err := s.webauthn()
	if err != nil {
		return nil, "", err
	}
	opts, data, err := w.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return nil, "", fmt.Errorf("passkey login: %w", err)
	}
	payload, err := json.Marshal(loginTicket{Data: *data, Expires: s.now().Add(ceremonyTTL).Unix()})
	if err != nil {
		return nil, "", fmt.Errorf("passkey login: %w", err)
	}
	enc := base64.RawURLEncoding
	return opts, enc.EncodeToString(payload) + "." + enc.EncodeToString(s.ticketMAC(payload)), nil
}

// ValidLoginTicket reports whether ticket is a login ticket this process signed and that has not expired. A finish
// without one (a second tab, a restart) is refused without counting as a failed sign-in.
func (s *Store) ValidLoginTicket(ticket string) bool {
	_, ok := s.openTicket(ticket)
	return ok
}

// openTicket verifies a ticket's signature and age and returns its ceremony.
func (s *Store) openTicket(ticket string) (webauthn.SessionData, bool) {
	enc := base64.RawURLEncoding
	p, m, ok := strings.Cut(ticket, ".")
	if !ok {
		return webauthn.SessionData{}, false
	}
	payload, err1 := enc.DecodeString(p)
	mac, err2 := enc.DecodeString(m)
	if err1 != nil || err2 != nil || !hmac.Equal(mac, s.ticketMAC(payload)) {
		return webauthn.SessionData{}, false
	}
	var t loginTicket
	if err := json.Unmarshal(payload, &t); err != nil || t.Data.Challenge == "" || !s.now().Before(time.Unix(t.Expires, 0)) {
		return webauthn.SessionData{}, false
	}
	return t.Data, true
}

// spend records a login challenge as used until its ticket expires and reports whether it was unused, so a
// ticket and its assertion log in once.
func (s *Store) spend(challenge string) bool {
	s.waMu.Lock()
	defer s.waMu.Unlock()
	now := s.now()
	if s.spent == nil {
		s.spent = map[string]time.Time{}
	}
	for k, until := range s.spent {
		if !now.Before(until) {
			delete(s.spent, k)
		}
	}
	if _, used := s.spent[challenge]; used {
		return false
	}
	s.spent[challenge] = now.Add(ceremonyTTL + time.Minute)
	return true
}

// BeginStepUp starts a passkey assertion for the session of cookie: it can be finished only by
// FinishStepUp with the same cookie.
func (s *Store) BeginStepUp(cookie string) (*protocol.CredentialAssertion, error) {
	return s.beginAssertion(ceremonyStepUp, hashToken(cookie))
}

func (s *Store) beginAssertion(kind ceremonyKind, session string) (*protocol.CredentialAssertion, error) {
	w, err := s.webauthn()
	if err != nil {
		return nil, err
	}
	opts, data, err := w.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return nil, fmt.Errorf("passkey login: %w", err)
	}
	s.remember(ceremony{kind: kind, data: *data, session: session})
	return opts, nil
}

// FinishPasskeyLogin verifies a navigator.credentials.get response against the ticket BeginPasskeyLogin gave
// the same browser. It does not apply the lockout; wrap it in Attempt.
func (s *Store) FinishPasskeyLogin(body io.Reader, ticket string) error {
	data, ok := s.openTicket(ticket)
	if !ok {
		return ErrPasskey
	}
	return s.verifyAssertion(body, data, func(challenge string) bool {
		// Spent only by a valid assertion: failures cannot fill the spent set, and a replay finds it there.
		return challenge == data.Challenge && s.spend(challenge)
	})
}

// FinishStepUp verifies the assertion begun by BeginStepUp for the same session cookie. It does not
// apply the lockout; wrap it in Attempt.
func (s *Store) FinishStepUp(cookie string, body io.Reader) error {
	return s.finishAssertion(body, ceremonyStepUp, hashToken(cookie))
}

func (s *Store) finishAssertion(body io.Reader, kind ceremonyKind, session string) error {
	raw, err := io.ReadAll(io.LimitReader(body, maxCeremonyBody))
	if err != nil {
		return ErrPasskey
	}
	parsed, err := protocol.ParseCredentialRequestResponseBody(bytes.NewReader(raw))
	if err != nil {
		return ErrPasskey
	}
	c, ok := s.takeFor(kind, parsed.Response.CollectedClientData.Challenge, "", session)
	if !ok {
		return ErrPasskey
	}
	return s.verifyAssertion(bytes.NewReader(raw), c.data, nil)
}

// verifyAssertion checks an assertion against a begun ceremony and records the passkey's use. accept, when set,
// runs after the signature verified and may still refuse (a spent login challenge).
func (s *Store) verifyAssertion(body io.Reader, data webauthn.SessionData, accept func(challenge string) bool) error {
	w, err := s.webauthn()
	if err != nil {
		return err
	}
	parsed, err := protocol.ParseCredentialRequestResponseBody(io.LimitReader(body, maxCeremonyBody))
	if err != nil {
		return ErrPasskey
	}
	if parsed.Response.CollectedClientData.Challenge != data.Challenge {
		return ErrPasskey
	}
	creds, err := s.credentials()
	if err != nil {
		return err
	}
	handler := func(_, handle []byte) (webauthn.User, error) {
		if !bytes.Equal(handle, userHandle) {
			return nil, ErrPasskey
		}
		return owner{creds: creds}, nil
	}
	_, cred, err := w.ValidatePasskeyLogin(handler, data, parsed)
	if err != nil {
		return ErrPasskey
	}
	if accept != nil && !accept(parsed.Response.CollectedClientData.Challenge) {
		return ErrPasskey
	}
	raw, err := json.Marshal(cred)
	if err != nil {
		return fmt.Errorf("passkey login: %w", err)
	}
	if _, err := s.DB.Exec(`UPDATE auth_passkeys SET credential = ?, last_used = ? WHERE id = ?`,
		string(raw), s.now().Unix(), credentialID(cred.ID)); err != nil {
		return fmt.Errorf("passkey login: %w", err)
	}
	return nil
}

// BeginPasskeyRegistration starts adding a passkey called name. enrollToken
// binds the ceremony to an enrolment link ("" when a session adds it).
func (s *Store) BeginPasskeyRegistration(enrollToken, name string) (*protocol.CredentialCreation, error) {
	w, err := s.webauthn()
	if err != nil {
		return nil, err
	}
	creds, err := s.credentials()
	if err != nil {
		return nil, err
	}
	opts, data, err := w.BeginRegistration(owner{creds: creds},
		webauthn.WithExclusions(webauthn.Credentials(creds).CredentialDescriptors()),
		webauthn.WithResidentKeyRequirement(protocol.ResidentKeyRequirementRequired),
		webauthn.WithConveyancePreference(protocol.PreferNoAttestation),
	)
	if err != nil {
		return nil, fmt.Errorf("passkey registration: %w", err)
	}
	s.remember(ceremony{kind: ceremonyRegister, data: *data, enroll: enrollHash(enrollToken), name: cleanName(name)})
	return opts, nil
}

// FinishPasskeyRegistration verifies a navigator.credentials.create response
// and stores the passkey under the name given at begin. With enrollToken the
// token is spent in the same step, after the response verified.
func (s *Store) FinishPasskeyRegistration(body io.Reader, enrollToken string) error {
	w, err := s.webauthn()
	if err != nil {
		return err
	}
	parsed, err := protocol.ParseCredentialCreationResponseBody(io.LimitReader(body, maxCeremonyBody))
	if err != nil {
		return ErrPasskey
	}
	c, ok := s.take(ceremonyRegister, parsed.Response.CollectedClientData.Challenge, enrollHash(enrollToken))
	if !ok {
		return ErrPasskey
	}
	creds, err := s.credentials()
	if err != nil {
		return err
	}
	cred, err := w.CreateCredential(owner{creds: creds}, c.data, parsed)
	if err != nil {
		return ErrPasskey
	}
	if enrollToken != "" {
		if err := s.ConsumeEnroll(enrollToken); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(cred)
	if err != nil {
		return fmt.Errorf("passkey registration: %w", err)
	}
	name := c.name
	if name == "" {
		name = "Passkey"
	}
	if _, err := s.DB.Exec(`INSERT INTO auth_passkeys(id, name, credential, created, last_used) VALUES (?, ?, ?, ?, NULL)`,
		credentialID(cred.ID), name, string(raw), s.now().Unix()); err != nil {
		return fmt.Errorf("passkey registration: %w", err)
	}
	via := "from a signed-in session"
	if enrollToken != "" {
		via = "with an enrolment link"
	}
	s.alert("Baton passkey added", fmt.Sprintf("Passkey %q was added %s. If this was not you, remove it in Settings and end all sessions.", name, via))
	return nil
}

func enrollHash(tok string) string {
	if tok == "" {
		return ""
	}
	return hashToken(tok)
}

func credentialID(id []byte) string { return base64.RawURLEncoding.EncodeToString(id) }

func cleanName(n string) string {
	n = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(n))
	if r := []rune(n); len(r) > maxPasskeyName {
		n = string(r[:maxPasskeyName])
	}
	return n
}
