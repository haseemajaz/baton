package auth

import (
	"baton/internal/safego"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// SessionCookieName is the Baton session cookie. The __Host- prefix makes
// the browser insist on Secure, Path=/ and no Domain.
const SessionCookieName = "__Host-baton"

const (
	sessionIdle     = 12 * time.Hour
	sessionAbsolute = 7 * 24 * time.Hour
	maxAgentLen     = 200
)

// Session is a live Baton session (the cookie value itself is never kept).
type Session struct {
	Created  time.Time
	LastSeen time.Time
	Expires  time.Time
	Agent    string
	// Method is how the session signed in (MethodPasskey, MethodTOTP,
	// MethodRecovery); "" for sessions from before it was recorded.
	Method string
	// PasskeyAt is the time of the session's latest passkey assertion: its login when it signed in
	// with a passkey, or a step-up (zero for none).
	PasskeyAt time.Time
}

// StepUpWindow is how recent a passkey assertion must be for the autopilot switches (enabling
// autopilot, auto-merge, project creation from Telegram, production-branch merges).
const StepUpWindow = 5 * time.Minute

// Fresh reports whether the session has a passkey assertion from the last StepUpWindow before now.
func (s Session) Fresh(now time.Time) bool {
	return !s.PasskeyAt.IsZero() && now.Sub(s.PasskeyAt) >= 0 && now.Sub(s.PasskeyAt) < StepUpWindow
}

// Login methods of a session.
const (
	MethodPasskey  = "passkey"
	MethodTOTP     = "totp"
	MethodRecovery = "recovery"
)

// SessionCookie is the Set-Cookie for a new session value: __Host-baton,
// Secure, HttpOnly, SameSite=Strict, Path=/, 7 days.
func SessionCookie(value string) *http.Cookie {
	return &http.Cookie{
		Name: SessionCookieName, Value: value, Path: "/",
		MaxAge: int(sessionAbsolute / time.Second), Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	}
}

// ClearSessionCookie deletes the session cookie in the browser.
func ClearSessionCookie() *http.Cookie {
	return &http.Cookie{
		Name: SessionCookieName, Value: "", Path: "/",
		MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	}
}

// NewSession opens a session and returns the cookie value (256 random bits).
// Only its SHA-256 is stored. agent is the User-Agent, kept for listing.
func (s *Store) NewSession(agent string) (string, error) {
	return s.NewSessionVia(agent, "")
}

// NewSessionVia opens a session that signed in with method.
func (s *Store) NewSessionVia(agent, method string) (string, error) {
	v, err := randomToken(32)
	if err != nil {
		return "", err
	}
	if len(agent) > maxAgentLen {
		agent = agent[:maxAgentLen]
	}
	now := s.now()
	if _, err := s.DB.Exec(`DELETE FROM auth_sessions WHERE expires <= ? OR last_seen <= ?`,
		now.Unix(), now.Add(-sessionIdle).Unix()); err != nil {
		return "", fmt.Errorf("session: %w", err)
	}
	var passkeyAt int64
	if method == MethodPasskey {
		passkeyAt = now.Unix() // the login was a passkey assertion
	}
	if _, err := s.DB.Exec(`INSERT INTO auth_sessions(hash, created, last_seen, expires, agent, method, passkey_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		hashToken(v), now.Unix(), now.Unix(), now.Add(sessionAbsolute).Unix(), agent, method, passkeyAt); err != nil {
		return "", fmt.Errorf("session: %w", err)
	}
	return v, nil
}

// Session looks up a cookie value. A live session's idle timer restarts; an
// expired one (12 h idle or 7 days old) is deleted and refused.
func (s *Store) Session(cookie string) (Session, bool) {
	if cookie == "" {
		return Session{}, false
	}
	h := hashToken(cookie)
	var c, seen, exp, pkAt int64
	var agent sql.NullString
	var method string
	err := s.DB.QueryRow(`SELECT created, last_seen, expires, agent, method, passkey_at FROM auth_sessions WHERE hash = ?`, h).Scan(&c, &seen, &exp, &agent, &method, &pkAt)
	if err != nil {
		return Session{}, false
	}
	now := s.now()
	if now.Unix() >= exp || now.Sub(time.Unix(seen, 0)) >= sessionIdle {
		_, _ = s.DB.Exec(`DELETE FROM auth_sessions WHERE hash = ?`, h)
		return Session{}, false
	}
	if _, err := s.DB.Exec(`UPDATE auth_sessions SET last_seen = ? WHERE hash = ?`, now.Unix(), h); err != nil {
		return Session{}, false
	}
	sess := Session{Created: time.Unix(c, 0), LastSeen: now, Expires: time.Unix(exp, 0), Agent: agent.String, Method: method}
	if pkAt > 0 {
		sess.PasskeyAt = time.Unix(pkAt, 0)
	}
	return sess, true
}

// StepUp records a passkey assertion now for the session of cookie (the caller verified it).
func (s *Store) StepUp(cookie string) error {
	res, err := s.DB.Exec(`UPDATE auth_sessions SET passkey_at = ? WHERE hash = ?`, s.now().Unix(), hashToken(cookie))
	if err != nil {
		return fmt.Errorf("step-up: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNoSession
	}
	return nil
}

// Revoke ends one session by its cookie value.
func (s *Store) Revoke(cookie string) error {
	if cookie == "" {
		return nil
	}
	if _, err := s.DB.Exec(`DELETE FROM auth_sessions WHERE hash = ?`, hashToken(cookie)); err != nil {
		return fmt.Errorf("revoke session: %w", err)
	}
	return nil
}

// RevokeAll ends every session and returns how many there were.
func (s *Store) RevokeAll() (int, error) {
	res, err := s.DB.Exec(`DELETE FROM auth_sessions`)
	if err != nil {
		return 0, fmt.Errorf("revoke sessions: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// Sessions lists live sessions, newest first.
func (s *Store) Sessions() ([]Session, error) {
	now := s.now()
	rows, err := s.DB.Query(`SELECT created, last_seen, expires, agent FROM auth_sessions
		WHERE expires > ? AND last_seen > ? ORDER BY created DESC`, now.Unix(), now.Add(-sessionIdle).Unix())
	if err != nil {
		return nil, fmt.Errorf("sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Session
	for rows.Next() {
		var c, seen, exp int64
		var agent sql.NullString
		if err := rows.Scan(&c, &seen, &exp, &agent); err != nil {
			return nil, fmt.Errorf("sessions: %w", err)
		}
		out = append(out, Session{Created: time.Unix(c, 0), LastSeen: time.Unix(seen, 0), Expires: time.Unix(exp, 0), Agent: agent.String})
	}
	return out, rows.Err()
}

// sessionLive reports whether cookie names a live session, without counting
// as activity (last_seen stays) and without deleting anything.
func (s *Store) sessionLive(cookie string) bool {
	if cookie == "" {
		return false
	}
	var seen, exp int64
	if err := s.DB.QueryRow(`SELECT last_seen, expires FROM auth_sessions WHERE hash = ?`, hashToken(cookie)).Scan(&seen, &exp); err != nil {
		return false
	}
	now := s.now()
	return now.Unix() < exp && now.Sub(time.Unix(seen, 0)) < sessionIdle
}

// watchSession returns a context that is cancelled once cookie's session
// ends (logout, logout-all, expiry), checked every StreamRecheck, so a
// long-lived response such as the SSE stream does not outlive it. The
// watcher stops with the request.
func (s *Store) watchSession(ctx context.Context, cookie string) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	every := s.StreamRecheck
	if every <= 0 {
		every = 20 * time.Second
	}
	go func() {
		// A panic in the check ends the watch by cancelling the stream: the safe side.
		safego.Do("session watcher", func() {
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if !s.sessionLive(cookie) {
						cancel()
						return
					}
				}
			}
		}, func(any) { cancel() })
	}()
	return ctx, cancel
}

// sessionFrom returns the request's live session.
func (s *Store) sessionFrom(r *http.Request) (string, bool) {
	v, _, ok := s.sessionOf(r)
	return v, ok
}

// sessionOf returns the request's live session cookie value and session.
func (s *Store) sessionOf(r *http.Request) (string, Session, bool) {
	ck, err := r.Cookie(SessionCookieName)
	if err != nil {
		return "", Session{}, false
	}
	sess, ok := s.Session(ck.Value)
	if !ok {
		return "", Session{}, false
	}
	return ck.Value, sess, true
}

var errNoSession = errors.New("sign in first")

// errStepUpNeedsPasskeySession is the refusal of a step-up in a session that was not signed in with a passkey.
var errStepUpNeedsPasskeySession = errors.New("this session was not signed in with a passkey: sign out and sign in again with your passkey to use this switch")
