package auth

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"
)

//go:embed enroll.html
var enrollPage []byte

const maxSmallBody = 4 << 10

// Handlers serves the /auth/* routes. Register it through web.Server.Routes.
type Handlers struct {
	Store *Store
	// Role is reported by GET /auth/me ("server").
	Role string
	// Identity is the server's identity mode, reported by GET /auth/me (config.IdentityAccess or
	// IdentityPasskey; "" = access).
	Identity string
	Log      *slog.Logger
	// TrustedProxy is server.trusted_proxy: failed sign-ins are logged with ClientIP(r, TrustedProxy).
	TrustedProxy string
}

// failed logs a refused sign-in or passkey check with the client address, never the tried value.
func (h *Handlers) failed(r *http.Request, method string, lockedUntil time.Time) {
	client := ClientIP(r, h.TrustedProxy)
	if !lockedUntil.IsZero() {
		h.log().Warn("auth: login locked", "method", method, "client", client, "until", lockedUntil.UTC().Format(time.RFC3339))
		return
	}
	h.log().Info("auth: sign-in failed", "method", method, "client", client)
}

func (h *Handlers) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

// Register adds the auth routes to mux.
func (h *Handlers) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/me", h.me)
	mux.HandleFunc("POST /auth/passkey/begin", h.passkeyBegin)
	mux.HandleFunc("POST /auth/passkey/finish", h.passkeyFinish)
	mux.HandleFunc("POST /auth/stepup/begin", h.stepUpBegin)
	mux.HandleFunc("POST /auth/stepup/finish", h.stepUpFinish)
	mux.HandleFunc("POST /auth/totp", h.totp)
	mux.HandleFunc("POST /auth/recovery", h.recovery)
	mux.HandleFunc("POST /auth/logout", h.logout)
	mux.HandleFunc("POST /auth/logout-all", h.logoutAll)
	mux.HandleFunc("POST /auth/passkey/register/begin", h.registerBegin)
	mux.HandleFunc("POST /auth/passkey/register/finish", h.registerFinish)
	mux.HandleFunc("POST /auth/passkey/{id}/remove", h.removePasskey)
	mux.HandleFunc("POST /auth/recovery/regenerate", h.regenerate)
	mux.HandleFunc("GET /auth/enroll/{token}", h.enrollPage)
	mux.HandleFunc("POST /auth/enroll/{token}/begin", h.enrollBegin)
	mux.HandleFunc("POST /auth/enroll/{token}/finish", h.enrollFinish)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *Handlers) internal(w http.ResponseWriter, what string, err error) {
	h.log().Error("auth: "+what, "err", err.Error())
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
}

func readBody(r *http.Request, v any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxSmallBody+1))
	if err != nil || len(b) > maxSmallBody {
		return errors.New("invalid JSON body")
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, v); err != nil {
		return errors.New("invalid JSON body")
	}
	return nil
}

func rfc3339(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// locked answers 429 with Retry-After and locked_until.
func (h *Handlers) locked(w http.ResponseWriter, until time.Time) {
	secs := int(math.Ceil(until.Sub(h.Store.now()).Seconds()))
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeJSON(w, http.StatusTooManyRequests, map[string]any{
		"error":        "too many failed attempts, login is locked",
		"locked_until": until.UTC().Format(time.RFC3339),
	})
}

func (h *Handlers) startSession(w http.ResponseWriter, r *http.Request, method string, extra map[string]any) {
	v, err := h.Store.NewSessionVia(r.UserAgent(), method)
	if err != nil {
		h.internal(w, "new session", err)
		return
	}
	http.SetCookie(w, SessionCookie(v))
	out := map[string]any{"ok": true}
	for k, x := range extra {
		out[k] = x
	}
	writeJSON(w, http.StatusOK, out)
}

// attempt runs a second-factor check under the lockout and answers.
func (h *Handlers) attempt(w http.ResponseWriter, r *http.Request, method string, check func() bool, extra func() map[string]any) {
	ok, until, err := h.Store.Attempt(check)
	switch {
	case err != nil:
		h.internal(w, "login attempt", err)
	case !until.IsZero():
		h.failed(r, method, until)
		h.locked(w, until)
	case !ok:
		h.failed(r, method, time.Time{})
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login failed"})
	default:
		var x map[string]any
		if extra != nil {
			x = extra()
		}
		h.startSession(w, r, method, x)
	}
}

type passkeyView struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Created  *string `json:"created"`
	LastUsed *string `json:"last_used"`
}

func (h *Handlers) me(w http.ResponseWriter, r *http.Request) {
	identity := h.Identity
	if identity == "" {
		identity = "access"
	}
	out := map[string]any{
		"role": h.Role, "identity": identity, "user": nil, "passkeys": []passkeyView{},
		"totp": h.Store.HasTOTP(), "totp_login": !h.Store.PasskeyOnly, "recovery_left": 0,
	}
	if _, ok := h.Store.sessionFrom(r); ok {
		id, _ := IdentityFrom(r.Context())
		out["user"] = map[string]string{"email": id.Email}
		ps, err := h.Store.Passkeys()
		if err != nil {
			h.internal(w, "list passkeys", err)
			return
		}
		views := make([]passkeyView, 0, len(ps))
		for _, p := range ps {
			views = append(views, passkeyView{ID: p.ID, Name: p.Name, Created: rfc3339(p.Created), LastUsed: rfc3339(p.LastUsed)})
		}
		out["passkeys"] = views
		n, err := h.Store.RecoveryLeft()
		if err != nil {
			h.internal(w, "recovery codes", err)
			return
		}
		out["recovery_left"] = n
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handlers) passkeyBegin(w http.ResponseWriter, _ *http.Request) {
	if until, locked := h.Store.Locked(); locked && !h.Store.PasskeyOnly {
		h.locked(w, until)
		return
	}
	opts, ticket, err := h.Store.BeginPasskeyLogin()
	if err != nil {
		h.internal(w, "passkey begin", err)
		return
	}
	http.SetCookie(w, LoginTicketCookie(ticket))
	writeJSON(w, http.StatusOK, opts)
}

func (h *Handlers) passkeyFinish(w http.ResponseWriter, r *http.Request) {
	var ticket string
	if c, err := r.Cookie(LoginTicketCookieName); err == nil {
		ticket = c.Value
	}
	http.SetCookie(w, ClearLoginTicketCookie()) // one finish per ticket, whatever the outcome
	if !h.Store.ValidLoginTicket(ticket) {
		// No login was begun in this browser (another tab began a newer one, it expired, Baton restarted): not a
		// guess at anything, so it does not count toward the lockout.
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login failed: the sign-in expired or was started in another tab; try again"})
		return
	}
	check := func() bool {
		err := h.Store.FinishPasskeyLogin(r.Body, ticket)
		if err != nil && !errors.Is(err, ErrPasskey) {
			h.log().Error("auth: passkey finish", "err", err.Error())
		}
		return err == nil
	}
	if h.Store.PasskeyOnly {
		// Not a guess: outside the lockout, and a failure (often a cancelled prompt) does not count.
		if !check() {
			h.failed(r, MethodPasskey, time.Time{})
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "login failed"})
			return
		}
		h.startSession(w, r, MethodPasskey, nil)
		return
	}
	h.attempt(w, r, MethodPasskey, check, nil)
}

// stepUpBegin starts a passkey assertion for the signed-in session: the autopilot switches need a
// fresh one (see Session.Fresh), not just a session that was born from a passkey long ago.
func (h *Handlers) stepUpBegin(w http.ResponseWriter, r *http.Request) {
	cookie, sess, ok := h.Store.sessionOf(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": errNoSession.Error()})
		return
	}
	if sess.Method != MethodPasskey {
		// the switches need a session signed in with a passkey; a passkey check inside another
		// kind of session does not make it one. Said here, so the UI does not ask in a loop.
		writeJSON(w, http.StatusForbidden, map[string]any{"error": errStepUpNeedsPasskeySession.Error(), "passkey_session_required": true})
		return
	}
	if until, locked := h.Store.Locked(); locked && !h.Store.PasskeyOnly {
		h.locked(w, until)
		return
	}
	opts, err := h.Store.BeginStepUp(cookie)
	if err != nil {
		h.internal(w, "step-up begin", err)
		return
	}
	writeJSON(w, http.StatusOK, opts)
}

// stepUpFinish verifies the assertion under the login lockout and stamps the session.
func (h *Handlers) stepUpFinish(w http.ResponseWriter, r *http.Request) {
	cookie, sess, ok := h.Store.sessionOf(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": errNoSession.Error()})
		return
	}
	if sess.Method != MethodPasskey {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": errStepUpNeedsPasskeySession.Error(), "passkey_session_required": true})
		return
	}
	check := func() bool {
		err := h.Store.FinishStepUp(cookie, r.Body)
		if err != nil && !errors.Is(err, ErrPasskey) {
			h.log().Error("auth: step-up finish", "err", err.Error())
		}
		return err == nil
	}
	var until time.Time
	var err error
	if h.Store.PasskeyOnly {
		ok = check() // a passkey assertion is not a guess (see Store.PasskeyOnly)
	} else {
		ok, until, err = h.Store.Attempt(check)
	}
	switch {
	case err != nil:
		h.internal(w, "step-up", err)
	case !until.IsZero():
		h.failed(r, "stepup", until)
		h.locked(w, until)
	case !ok:
		h.failed(r, "stepup", time.Time{})
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "passkey check failed"})
	default:
		if err := h.Store.StepUp(cookie); err != nil {
			h.internal(w, "step-up", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "valid_seconds": int(StepUpWindow / time.Second)})
	}
}

type codeBody struct {
	Code string `json:"code"`
}

// enrolTOTPShown reports whether enrolment offers the TOTP secret: not in passkey mode, where a code does not
// sign in.
func enrolTOTPShown(s *Store) bool { return !s.PasskeyOnly }

// errTOTPOff is the answer to a TOTP sign-in in passkey mode (Store.PasskeyOnly).
var errTOTPOff = errors.New("authenticator codes do not sign in without Cloudflare Access: use a passkey or a recovery code")

func (h *Handlers) totp(w http.ResponseWriter, r *http.Request) {
	if h.Store.PasskeyOnly {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": errTOTPOff.Error()})
		return
	}
	var b codeBody
	if err := readBody(r, &b); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	h.attempt(w, r, MethodTOTP, func() bool { return h.Store.VerifyTOTP(b.Code) }, nil)
}

func (h *Handlers) recovery(w http.ResponseWriter, r *http.Request) {
	var b codeBody
	if err := readBody(r, &b); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	h.attempt(w, r, MethodRecovery, func() bool { return h.Store.UseRecovery(b.Code) }, func() map[string]any {
		n, _ := h.Store.RecoveryLeft()
		h.Store.alert("Baton sign-in with a recovery code",
			fmt.Sprintf("Someone signed in with a recovery code (%d left). If this was not you, sign in with your passkey, replace the recovery codes and end all sessions.", n))
		return map[string]any{"recovery_left": n}
	})
}

func (h *Handlers) logout(w http.ResponseWriter, r *http.Request) {
	if ck, err := r.Cookie(SessionCookieName); err == nil {
		if err := h.Store.Revoke(ck.Value); err != nil {
			h.internal(w, "logout", err)
			return
		}
	}
	http.SetCookie(w, ClearSessionCookie())
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// requireSession answers 401 and returns false without a live session.
func (h *Handlers) requireSession(w http.ResponseWriter, r *http.Request) bool {
	if _, ok := h.Store.sessionFrom(r); !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": errNoSession.Error()})
		return false
	}
	return true
}

// errManageNeedsPasskeySession and errManageStepUp refuse a change to who can sign in (a passkey added or removed,
// new recovery codes) from a session that was not signed in with a passkey or has no passkey check from the last
// five minutes. A recovery code is break-glass: it must not be enough to take the account over (T-54 review).
var (
	errManageNeedsPasskeySession = errors.New("this session was not signed in with a passkey: sign out and sign in again with your passkey to change passkeys or recovery codes")
	errManageStepUp              = errors.New("step-up: confirm with your passkey again (a passkey check within the last 5 minutes is needed)")
)

// requireFreshPasskey answers and returns false unless the request has a live session signed in with a passkey that
// confirmed one within StepUpWindow. The 403 carries passkey_session_required or step_up, as the switches' refusals do.
func (h *Handlers) requireFreshPasskey(w http.ResponseWriter, r *http.Request) bool {
	_, sess, ok := h.Store.sessionOf(r)
	switch {
	case !ok:
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": errNoSession.Error()})
	case sess.Method != MethodPasskey:
		writeJSON(w, http.StatusForbidden, map[string]any{"error": errManageNeedsPasskeySession.Error(), "passkey_session_required": true})
	case !sess.Fresh(h.Store.now()):
		writeJSON(w, http.StatusForbidden, map[string]any{"error": errManageStepUp.Error(), "step_up": true})
	default:
		return true
	}
	return false
}

// logoutAll ends every session. Any session may (a lost device is signed out from a recovery session too); it never
// touches passkeys or recovery codes.
func (h *Handlers) logoutAll(w http.ResponseWriter, r *http.Request) {
	if !h.requireSession(w, r) {
		return
	}
	n, err := h.Store.RevokeAll()
	if err != nil {
		h.internal(w, "logout all", err)
		return
	}
	http.SetCookie(w, ClearSessionCookie())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "revoked": n})
}

type nameBody struct {
	Name string `json:"name"`
}

func (h *Handlers) registerBegin(w http.ResponseWriter, r *http.Request) {
	if !h.requireFreshPasskey(w, r) {
		return
	}
	var b nameBody
	if err := readBody(r, &b); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	opts, err := h.Store.BeginPasskeyRegistration("", b.Name)
	if err != nil {
		h.internal(w, "passkey register begin", err)
		return
	}
	writeJSON(w, http.StatusOK, opts)
}

func (h *Handlers) registerFinish(w http.ResponseWriter, r *http.Request) {
	if !h.requireFreshPasskey(w, r) {
		return
	}
	if err := h.Store.FinishPasskeyRegistration(r.Body, ""); err != nil {
		if errors.Is(err, ErrPasskey) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		h.internal(w, "passkey register finish", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handlers) removePasskey(w http.ResponseWriter, r *http.Request) {
	if !h.requireFreshPasskey(w, r) {
		return
	}
	ok, err := h.Store.RemovePasskey(r.PathValue("id"))
	switch {
	case errors.Is(err, ErrLastFactor):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case err != nil:
		h.internal(w, "remove passkey", err)
	case !ok:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such passkey"})
	default:
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (h *Handlers) regenerate(w http.ResponseWriter, r *http.Request) {
	if !h.requireFreshPasskey(w, r) {
		return
	}
	codes, err := h.Store.RecoveryCodes()
	if err != nil {
		h.internal(w, "regenerate recovery codes", err)
		return
	}
	h.Store.alert("Baton recovery codes replaced",
		"The recovery codes were replaced; the old ones stop working now. If this was not you, sign in with your passkey, replace them again and end all sessions.")
	writeJSON(w, http.StatusOK, map[string]any{"codes": codes})
}

func (h *Handlers) enrollPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if err := h.Store.CheckEnroll(r.PathValue("token")); err != nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, ErrEnroll.Error()+". Run `baton auth enroll` on the server for a new one.\n")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	_, _ = w.Write(enrollPage)
}

func (h *Handlers) enrollBegin(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	if err := h.Store.CheckEnroll(tok); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": ErrEnroll.Error()})
		return
	}
	if !h.Store.SecretsReady() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": ErrNoSecrets.Error()})
		return
	}
	var b nameBody
	if err := readBody(r, &b); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	opts, err := h.Store.BeginPasskeyRegistration(tok, b.Name)
	if err != nil {
		h.internal(w, "enrol begin", err)
		return
	}
	writeJSON(w, http.StatusOK, opts)
}

// enrollFinish stores the first passkey, spends the token and, when none
// exist yet, creates the TOTP secret and recovery codes; it shows them once
// and opens a session.
func (h *Handlers) enrollFinish(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	if err := h.Store.CheckEnroll(tok); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": ErrEnroll.Error()})
		return
	}
	switch err := h.Store.FinishPasskeyRegistration(r.Body, tok); {
	case errors.Is(err, ErrEnroll):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	case errors.Is(err, ErrPasskey):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	case err != nil:
		h.internal(w, "enrol finish", err)
		return
	}
	extra := map[string]any{"totp": nil, "recovery_codes": nil}
	secret, err := h.Store.TOTPToShow()
	if err != nil {
		h.internal(w, "enrol totp", err)
		return
	}
	if secret != "" && enrolTOTPShown(h.Store) {
		id, _ := IdentityFrom(r.Context())
		account := id.Email
		if account == "" {
			account = "baton"
		}
		extra["totp"] = map[string]string{"secret": secret, "uri": TOTPURI(secret, account, "Baton")}
	}
	if n, err := h.Store.RecoveryLeft(); err != nil {
		h.internal(w, "enrol recovery", err)
		return
	} else if n == 0 {
		codes, err := h.Store.RecoveryCodes()
		if err != nil {
			h.internal(w, "enrol recovery", err)
			return
		}
		extra["recovery_codes"] = codes
	}
	// Enrolment just registered a passkey with the one-time link.
	h.startSession(w, r, MethodPasskey, extra)
}
