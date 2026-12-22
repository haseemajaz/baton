package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"baton/internal/credentials"
	"baton/internal/safego"
	"baton/internal/state"
)

const (
	enrollTTL     = 10 * time.Minute
	lockFailures  = 5
	lockWindow    = 15 * time.Minute
	lockDuration  = 15 * time.Minute
	failureMaxAge = 24 * time.Hour
)

// ErrEnroll is returned for an unknown, used or expired enrolment token.
var ErrEnroll = errors.New("enrolment link is invalid, used or expired")

// Store keeps the second factor: passkeys, the TOTP secret, recovery codes,
// sessions, enrolment tokens and the failure log. Secrets (TOTP secret,
// pepper) live in Creds; SQLite holds only hashes and public keys.
type Store struct {
	DB    *state.DB
	Creds credentials.Store
	Now   func() time.Time
	// PublicHost is the server's public host name: the WebAuthn RP ID, the
	// only accepted WebAuthn origin (https://PublicHost) and the host of
	// enrolment URLs.
	PublicHost string
	// PasskeyOnly is passkey mode (server.identity = "passkey", T-54): no Cloudflare Access in front. TOTP
	// sign-in is refused (six digits behind a lockout are too little on their own), and passkey assertions are
	// neither blocked by the lockout nor counted as failures (they cannot be guessed), so a stranger trying
	// recovery codes cannot keep the owner out. Recovery codes stay under the lockout.
	PasskeyOnly bool
	// OnLockout sends the lockout alert (Telegram): at most once per lockoutAlertEvery, with the number of
	// lockouts since the last alert that were not sent (without Access anyone can lock code sign-in every 15
	// minutes, and an alert for each would bury the others).
	OnLockout func(missed int)
	// OnSecurity sends a security alert (Telegram) whatever the notification toggles say: a sign-in with a
	// recovery code, a passkey added or removed. Never given a secret.
	OnSecurity func(title, body string)
	// StreamRecheck is how often an open event stream re-checks its
	// session (0 = 20 s, the UI's SSE heartbeat).
	StreamRecheck time.Duration

	mu       sync.Mutex // serialises Attempt (lockout)
	totpMu   sync.Mutex
	totpLast int64 // last accepted TOTP step; older or equal steps are refused
	waMu     sync.Mutex
	pending  map[string]ceremony // ceremonies bound to a session or an enrolment token
	// ticketKey signs login tickets (made on first use, per process); spent holds the login challenges used,
	// until their tickets expire.
	ticketKey []byte
	spent     map[string]time.Time
	// lockAlertAt is when the last lockout alert went out; lockMissed counts the lockouts since then.
	lockAlertAt time.Time
	lockMissed  int
}

// alert sends a security alert when OnSecurity is set, from its own goroutine: a slow notifier (Telegram) never
// holds the answer.
func (s *Store) alert(title, body string) {
	if f := s.OnSecurity; f != nil {
		safego.Go("auth alert", func() { f(title, body) })
	}
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// randomToken returns n random bytes, base64url encoded without padding.
func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("random: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// hashToken is the stored form of a high-entropy bearer value (session
// cookie, enrolment token): SHA-256, hex.
func hashToken(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

// BeginEnroll creates a one-time enrolment URL valid for 10 minutes:
// https://PublicHost/auth/enroll/<token>. Only the token's hash is stored.
func (s *Store) BeginEnroll() (string, error) {
	if s.PublicHost == "" {
		return "", errors.New("enrol: server.public_host is not set")
	}
	tok, err := randomToken(32)
	if err != nil {
		return "", err
	}
	now := s.now()
	if _, err := s.DB.Exec(`DELETE FROM auth_enroll WHERE expires <= ?`, now.Unix()); err != nil {
		return "", fmt.Errorf("enrol: %w", err)
	}
	if _, err := s.DB.Exec(`INSERT INTO auth_enroll(hash, expires) VALUES (?, ?)`, hashToken(tok), now.Add(enrollTTL).Unix()); err != nil {
		return "", fmt.Errorf("enrol: %w", err)
	}
	return "https://" + s.PublicHost + "/auth/enroll/" + tok, nil
}

// CheckEnroll reports whether tok is a live, unused enrolment token.
func (s *Store) CheckEnroll(tok string) error {
	if tok == "" {
		return ErrEnroll
	}
	var n int
	err := s.DB.QueryRow(`SELECT count(*) FROM auth_enroll WHERE hash = ? AND expires > ?`, hashToken(tok), s.now().Unix()).Scan(&n)
	if err != nil {
		return fmt.Errorf("enrol: %w", err)
	}
	if n != 1 {
		return ErrEnroll
	}
	return nil
}

// ConsumeEnroll spends tok; it succeeds once, within 10 minutes.
func (s *Store) ConsumeEnroll(tok string) error {
	if tok == "" {
		return ErrEnroll
	}
	res, err := s.DB.Exec(`DELETE FROM auth_enroll WHERE hash = ? AND expires > ?`, hashToken(tok), s.now().Unix())
	if err != nil {
		return fmt.Errorf("enrol: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrEnroll
	}
	return nil
}

// Locked reports whether login is locked and until when: 5 failures within
// 15 minutes lock it for 15 minutes from the fifth.
func (s *Store) Locked() (time.Time, bool) {
	until, err := s.lockedUntil()
	if err != nil {
		// Fail closed: a broken failure log locks login.
		return s.now().Add(lockDuration), true
	}
	return until, !until.IsZero()
}

func (s *Store) lockedUntil() (time.Time, error) {
	now := s.now()
	rows, err := s.DB.Query(`SELECT ts FROM auth_failures WHERE ts > ? ORDER BY ts`, now.Add(-lockWindow-lockDuration).Unix())
	if err != nil {
		return time.Time{}, fmt.Errorf("failures: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ts []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return time.Time{}, fmt.Errorf("failures: %w", err)
		}
		ts = append(ts, v)
	}
	if err := rows.Err(); err != nil {
		return time.Time{}, fmt.Errorf("failures: %w", err)
	}
	var until time.Time
	for i := 0; i+lockFailures-1 < len(ts); i++ {
		last := ts[i+lockFailures-1]
		if last-ts[i] <= int64(lockWindow/time.Second) {
			if u := time.Unix(last, 0).Add(lockDuration); u.After(until) {
				until = u
			}
		}
	}
	if !until.After(now) {
		return time.Time{}, nil
	}
	return until, nil
}

// lockoutAlertEvery is the least time between two lockout alerts.
const lockoutAlertEvery = time.Hour

// lockoutAlert sends the lockout alert unless one went out within lockoutAlertEvery; then it only counts. Called
// with s.mu held.
func (s *Store) lockoutAlert(now time.Time) {
	if !s.lockAlertAt.IsZero() && now.Sub(s.lockAlertAt) < lockoutAlertEvery {
		s.lockMissed++
		return
	}
	missed := s.lockMissed
	s.lockAlertAt, s.lockMissed = now, 0
	if s.OnLockout != nil {
		s.OnLockout(missed)
	}
}

// Attempt runs one second-factor check under the lockout rules. While
// locked, check is not run and lockedUntil is set. A failed check is
// recorded; the failure that locks login fires OnLockout once.
func (s *Store) Attempt(check func() bool) (ok bool, lockedUntil time.Time, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if until, locked := s.Locked(); locked {
		return false, until, nil
	}
	if check() {
		return true, time.Time{}, nil
	}
	now := s.now()
	if _, err := s.DB.Exec(`INSERT INTO auth_failures(ts) VALUES (?)`, now.Unix()); err != nil {
		return false, time.Time{}, fmt.Errorf("record failure: %w", err)
	}
	_, _ = s.DB.Exec(`DELETE FROM auth_failures WHERE ts < ?`, now.Add(-failureMaxAge).Unix())
	if until, locked := s.Locked(); locked {
		s.lockoutAlert(now)
		return false, until, nil
	}
	return false, time.Time{}, nil
}
