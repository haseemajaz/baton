package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // RFC 6238 TOTP uses HMAC-SHA-1; authenticator apps expect it.
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"baton/internal/credentials"
)

const (
	credTOTP      = "totp"
	credPepper    = "pepper"
	totpStep      = 30
	totpDigits    = 6
	recoveryCount = 10
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// totpAt is the RFC 6238 code (HMAC-SHA-1, 30 s steps) for time t.
func totpAt(secret []byte, t time.Time, digits int) string {
	return hotp(secret, uint64(t.Unix()/totpStep), digits)
}

func hotp(secret []byte, counter uint64, digits int) string {
	mac := hmac.New(sha1.New, secret)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	mod := uint32(1)
	for range digits {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", digits, v%mod)
}

// ErrNoSecrets means the TOTP secret or the recovery pepper is missing. In
// the server role serve cannot create them (/etc/baton/credentials is
// read-only under ProtectSystem=strict); `baton auth enroll` does.
var ErrNoSecrets = errors.New("TOTP secret or recovery pepper missing: run `baton auth enroll` on the server as user baton")

// InitSecrets creates the TOTP secret (160 bit) and the recovery pepper
// (256 bit) when they are missing and returns the names it created. Only
// `baton auth enroll` calls it, outside the service sandbox; serve only reads.
func (s *Store) InitSecrets() ([]string, error) {
	var created []string
	for _, c := range []struct {
		name string
		size int
		enc  func([]byte) string
	}{
		{credTOTP, 20, b32.EncodeToString},
		{credPepper, 32, hex.EncodeToString},
	} {
		v, err := s.Creds.Get(c.name)
		if err != nil && !errors.Is(err, credentials.ErrNotFound) {
			return created, fmt.Errorf("read %s: %w", c.name, err)
		}
		if v != "" {
			continue
		}
		b := make([]byte, c.size)
		if _, err := rand.Read(b); err != nil {
			return created, fmt.Errorf("random: %w", err)
		}
		if err := s.Creds.Set(c.name, c.enc(b)); err != nil {
			return created, fmt.Errorf("store %s: %w", c.name, err)
		}
		created = append(created, c.name)
	}
	return created, nil
}

// SecretsReady reports whether the TOTP secret and the pepper are set.
func (s *Store) SecretsReady() bool { return s.Creds.Has(credTOTP) && s.Creds.Has(credPepper) }

// TOTPSecret returns the base32 TOTP secret from credential "totp". It never
// creates one: see InitSecrets.
func (s *Store) TOTPSecret() (string, error) {
	v, err := s.Creds.Get(credTOTP)
	if err == nil && v != "" {
		return v, nil
	}
	if err != nil && !errors.Is(err, credentials.ErrNotFound) {
		return "", fmt.Errorf("read totp secret: %w", err)
	}
	return "", ErrNoSecrets
}

// ResetTOTP replaces the TOTP secret with a fresh 160-bit one and returns it.
// It writes the credential store, so only the CLI calls it; the caller shows
// the secret, so it is marked as shown.
func (s *Store) ResetTOTP() (string, error) {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("random: %w", err)
	}
	v := b32.EncodeToString(b)
	if err := s.Creds.Set(credTOTP, v); err != nil {
		return "", fmt.Errorf("store totp secret: %w", err)
	}
	s.totpMu.Lock()
	s.totpLast = 0
	s.totpMu.Unlock()
	if err := s.markTOTPShown(v); err != nil {
		return "", err
	}
	return v, nil
}

// metaTOTPShown is the auth_meta key holding the hash of the TOTP secret
// that was last shown to the owner (at enrolment or by reset-totp).
const metaTOTPShown = "totp_shown"

// TOTPToShow returns the TOTP secret when it has not been shown yet and
// marks it shown; "" when it was shown before.
func (s *Store) TOTPToShow() (string, error) {
	v, err := s.TOTPSecret()
	if err != nil {
		return "", err
	}
	var shown string
	err = s.DB.QueryRow(`SELECT value FROM auth_meta WHERE key = ?`, metaTOTPShown).Scan(&shown)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("totp shown: %w", err)
	}
	if shown == hashToken(v) {
		return "", nil
	}
	if err := s.markTOTPShown(v); err != nil {
		return "", err
	}
	return v, nil
}

func (s *Store) markTOTPShown(secret string) error {
	if _, err := s.DB.Exec(`INSERT INTO auth_meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, metaTOTPShown, hashToken(secret)); err != nil {
		return fmt.Errorf("totp shown: %w", err)
	}
	return nil
}

// HasTOTP reports whether a TOTP secret is set.
func (s *Store) HasTOTP() bool { return s.Creds.Has(credTOTP) }

// TOTPURI is the otpauth:// URI an authenticator app scans.
func TOTPURI(secret, account, issuer string) string {
	q := url.Values{}
	q.Set("secret", secret)
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", strconv.Itoa(totpDigits))
	q.Set("period", strconv.Itoa(totpStep))
	return "otpauth://totp/" + url.PathEscape(issuer) + ":" + url.PathEscape(account) + "?" + q.Encode()
}

// VerifyTOTP accepts the code of the current, previous or next 30 s step.
// A step at or before the last accepted one is refused, so a code cannot be
// used twice. It does not apply the lockout; wrap it in Attempt.
func (s *Store) VerifyTOTP(code string) bool {
	code = strings.TrimSpace(code)
	if len(code) != totpDigits || strings.Trim(code, "0123456789") != "" {
		return false
	}
	v, err := s.Creds.Get(credTOTP)
	if err != nil || v == "" {
		return false
	}
	secret, err := b32.DecodeString(strings.ToUpper(v))
	if err != nil {
		return false
	}
	s.totpMu.Lock()
	defer s.totpMu.Unlock()
	last := s.totpLast
	if stored, err := s.lastTOTPStep(); err != nil {
		return false // cannot prove the code is unused
	} else if stored > last {
		last = stored
	}
	now := s.now().Unix() / totpStep
	matched := int64(-1)
	for _, step := range []int64{now - 1, now, now + 1} {
		want := hotp(secret, uint64(step), totpDigits)
		if subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 && step > last {
			matched = step
		}
	}
	if matched < 0 {
		return false
	}
	// The conditional upsert is the durable check: another process (or a
	// restart) that accepted this step or a later one makes it affect no row.
	res, err := s.DB.Exec(`INSERT INTO auth_meta (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
		WHERE CAST(auth_meta.value AS INTEGER) < CAST(excluded.value AS INTEGER)`, metaTOTPStep, strconv.FormatInt(matched, 10))
	if err != nil {
		return false
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false
	}
	s.totpLast = matched
	return true
}

// metaTOTPStep is the auth_meta key of the last accepted TOTP step.
const metaTOTPStep = "totp_last_step"

// lastTOTPStep reads the last accepted TOTP step (0 when none).
func (s *Store) lastTOTPStep() (int64, error) {
	var v string
	err := s.DB.QueryRow(`SELECT value FROM auth_meta WHERE key = ?`, metaTOTPStep).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(v, 10, 64)
}

// pepper returns the recovery-code pepper from credential "pepper". It
// never creates one: see InitSecrets.
func (s *Store) pepper() ([]byte, error) {
	v, err := s.Creds.Get(credPepper)
	if err != nil && !errors.Is(err, credentials.ErrNotFound) {
		return nil, fmt.Errorf("read pepper: %w", err)
	}
	if v == "" {
		return nil, ErrNoSecrets
	}
	return hex.DecodeString(v)
}

func normalizeRecovery(code string) string {
	r := strings.NewReplacer("-", "", " ", "", "\t", "")
	return strings.ToUpper(r.Replace(strings.TrimSpace(code)))
}

// recoveryHash is HMAC-SHA-256 keyed with the pepper (no bcrypt: the codes
// carry 60 random bits and the pepper never leaves the credential store).
func recoveryHash(pepper []byte, code string) string {
	m := hmac.New(sha256.New, pepper)
	m.Write([]byte(normalizeRecovery(code)))
	return hex.EncodeToString(m.Sum(nil))
}

// RecoveryCodes replaces all recovery codes with 10 fresh ones and returns
// them; they are shown once and only their hashes are kept.
func (s *Store) RecoveryCodes() ([]string, error) {
	p, err := s.pepper()
	if err != nil {
		return nil, err
	}
	codes := make([]string, recoveryCount)
	for i := range codes {
		b := make([]byte, 8)
		if _, err := rand.Read(b); err != nil {
			return nil, fmt.Errorf("random: %w", err)
		}
		v := b32.EncodeToString(b)[:12]
		codes[i] = v[:4] + "-" + v[4:8] + "-" + v[8:]
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, fmt.Errorf("recovery codes: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM auth_recovery`); err != nil {
		return nil, fmt.Errorf("recovery codes: %w", err)
	}
	for _, c := range codes {
		if _, err := tx.Exec(`INSERT INTO auth_recovery(hash, used_at) VALUES (?, NULL)`, recoveryHash(p, c)); err != nil {
			return nil, fmt.Errorf("recovery codes: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("recovery codes: %w", err)
	}
	return codes, nil
}

// UseRecovery spends a recovery code; each works once. It does not apply the
// lockout; wrap it in Attempt.
func (s *Store) UseRecovery(code string) bool {
	if normalizeRecovery(code) == "" {
		return false
	}
	p, err := s.pepper()
	if err != nil {
		return false
	}
	res, err := s.DB.Exec(`UPDATE auth_recovery SET used_at = ? WHERE hash = ? AND used_at IS NULL`, s.now().Unix(), recoveryHash(p, code))
	if err != nil {
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n == 1
}

// RecoveryLeft counts unused recovery codes.
func (s *Store) RecoveryLeft() (int, error) {
	var n int
	if err := s.DB.QueryRow(`SELECT count(*) FROM auth_recovery WHERE used_at IS NULL`).Scan(&n); err != nil {
		return 0, fmt.Errorf("recovery codes: %w", err)
	}
	return n, nil
}
