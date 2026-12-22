package satellite

import (
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Pairing codes let a new satellite get its device token without copying
// the token itself: The owner clicks Add device in the browser, the server
// shows a one-time code, and `baton satellite join --code` on the new
// machine exchanges it (POST /api/sat/pair, behind the Access service
// token) for a device token. Only the SHA-256 of a code is stored.
const (
	// PairCodeTTL is how long a pairing code is valid.
	PairCodeTTL = 10 * time.Minute
	// pairCodeLen is the code length in Crockford base32 characters
	// (50 random bits), shown as two groups of five.
	pairCodeLen = 10
	// pairCreateLimit codes may be created per pairCreateWindow.
	pairCreateLimit  = 10
	pairCreateWindow = time.Hour
	// More than pairFailLimit failed redemptions within pairFailWindow
	// refuse every redemption until they age out.
	pairFailLimit  = 10
	pairFailWindow = 15 * time.Minute
	// pairKeep is how long used or expired codes and old failures are kept.
	pairKeep = 24 * time.Hour
)

// crockford is the Crockford base32 alphabet (no I, L, O, U).
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// Errors of the pairing flow. ErrBadPairCode is deliberately generic: an
// unknown, used and expired code look the same to the caller.
var (
	ErrBadPairCode = errors.New("pairing code unknown, used or expired")
	ErrRateLimited = errors.New("too many pairing attempts; wait 15 minutes")
)

// NormalizePairCode turns user input into the canonical 10-character code:
// case-insensitive, dashes and spaces ignored, I and L read as 1, O as 0.
// ok is false when the result is not a well-formed code.
func NormalizePairCode(in string) (string, bool) {
	var b strings.Builder
	for _, r := range strings.ToUpper(in) {
		switch r {
		case '-', ' ':
			continue
		case 'I', 'L':
			r = '1'
		case 'O':
			r = '0'
		}
		if !strings.ContainsRune(crockford, r) {
			return "", false
		}
		b.WriteRune(r)
	}
	if b.Len() != pairCodeLen {
		return "", false
	}
	return b.String(), true
}

// formatPairCode shows a canonical code as XXXXX-XXXXX.
func formatPairCode(c string) string { return c[:5] + "-" + c[5:] }

func newPairCode() (string, error) {
	buf := make([]byte, pairCodeLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	out := make([]byte, pairCodeLen)
	for i, b := range buf {
		out[i] = crockford[int(b)%len(crockford)] // 256 % 32 == 0: no bias
	}
	return string(out), nil
}

// NewPairCode creates a one-time pairing code for a device called name,
// valid PairCodeTTL. by names who asked (audit). At most pairCreateLimit
// codes are created per hour (ErrRateLimited).
func (s *Server) NewPairCode(name, by string) (code string, expires time.Time, err error) {
	name, err = validDeviceName(name)
	if err != nil {
		return "", time.Time{}, err
	}
	now := s.now()
	if _, err := s.DB.Exec(`DELETE FROM pair_codes WHERE expires < ?`, now.Add(-pairKeep).Unix()); err != nil {
		return "", time.Time{}, fmt.Errorf("pairing code: %w", err)
	}
	var n int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM pair_codes WHERE created > ?`, now.Add(-pairCreateWindow).Unix()).Scan(&n); err != nil {
		return "", time.Time{}, fmt.Errorf("pairing code: %w", err)
	}
	if n >= pairCreateLimit {
		return "", time.Time{}, ErrRateLimited
	}
	c, err := newPairCode()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("pairing code: %w", err)
	}
	expires = now.Add(PairCodeTTL)
	if _, err := s.DB.Exec(`INSERT INTO pair_codes (hash, name, created, expires, used, device_id, created_by) VALUES (?, ?, ?, ?, 0, '', ?)`,
		hashToken(c), name, now.Unix(), expires.Unix(), by); err != nil {
		return "", time.Time{}, fmt.Errorf("pairing code: %w", err)
	}
	return formatPairCode(c), expires, nil
}

// RedeemPairCode exchanges a pairing code for a new device: in one
// transaction the code is marked used (only if unused and unexpired) and
// the device is created, so a code yields at most one token. Failures are
// counted; more than pairFailLimit within pairFailWindow refuse every
// redemption (ErrRateLimited).
func (s *Server) RedeemPairCode(code string) (id, token, name string, err error) {
	now := s.now()
	var fails int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM pair_failures WHERE ts > ?`, now.Add(-pairFailWindow).Unix()).Scan(&fails); err != nil {
		return "", "", "", fmt.Errorf("pairing: %w", err)
	}
	if fails > pairFailLimit {
		return "", "", "", ErrRateLimited
	}
	c, ok := NormalizePairCode(code)
	if !ok {
		return "", "", "", s.pairFailed(now)
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return "", "", "", fmt.Errorf("pairing: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	h := hashToken(c)
	res, err := tx.Exec(`UPDATE pair_codes SET used = ? WHERE hash = ? AND used = 0 AND expires > ?`, now.Unix(), h, now.Unix())
	if err != nil {
		return "", "", "", fmt.Errorf("pairing: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		_ = tx.Rollback()
		return "", "", "", s.pairFailed(now)
	}
	if err := tx.QueryRow(`SELECT name FROM pair_codes WHERE hash = ?`, h).Scan(&name); err != nil {
		return "", "", "", fmt.Errorf("pairing: %w", err)
	}
	if id, token, err = s.pairDevice(tx, name); err != nil {
		return "", "", "", err
	}
	if _, err := tx.Exec(`UPDATE pair_codes SET device_id = ? WHERE hash = ?`, id, h); err != nil {
		return "", "", "", fmt.Errorf("pairing: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", "", "", fmt.Errorf("pairing: %w", err)
	}
	return id, token, name, nil
}

// pairFailed records a failed redemption and returns ErrBadPairCode, or
// ErrRateLimited once this failure crosses the limit.
func (s *Server) pairFailed(now time.Time) error {
	if _, err := s.DB.Exec(`DELETE FROM pair_failures WHERE ts < ?`, now.Add(-pairKeep).Unix()); err != nil {
		s.log().Warn("pairing: prune failures", "error", err)
	}
	if _, err := s.DB.Exec(`INSERT INTO pair_failures (ts) VALUES (?)`, now.Unix()); err != nil {
		s.log().Warn("pairing: record failure", "error", err)
	}
	var fails int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM pair_failures WHERE ts > ?`, now.Add(-pairFailWindow).Unix()).Scan(&fails); err == nil && fails > pairFailLimit {
		s.log().Warn("pairing: too many failed pairing codes; redemptions refused for 15 minutes", "failures", fails)
		return ErrRateLimited
	}
	return ErrBadPairCode
}
