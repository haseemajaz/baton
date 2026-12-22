package web

import (
	"errors"
	"net/http"
	"time"

	"baton/internal/safego"
)

// contentSecurityPolicy is the policy of every response. The UI is one embedded bundle
// (no CDN, no inline script, no web fonts): scripts, styles, images and the event stream
// are the app's own origin; inline styles are React's style attributes; data: images are
// the UI's CSS icons. Nothing may frame the app (clickjacking) or post a form elsewhere.
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; font-src 'self'; connect-src 'self'; object-src 'none'; " +
	"base-uri 'self'; form-action 'self'; frame-ancestors 'none'"

// setSecurityHeaders puts the response headers every answer of Baton carries.
func setSecurityHeaders(h http.Header) {
	h.Set("Content-Security-Policy", contentSecurityPolicy)
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
}

// longHandlerMargin is added to a handler's own bound when its write deadline is extended.
const longHandlerMargin = time.Minute

// extendWriteDeadline lets a handler that may legitimately run longer than the server's write
// timeout (10 min) still write its answer: the deadline moves to now + bound + a margin. Without
// it the work finishes (it is detached from the request) but the browser gets a dropped
// connection instead of the result. Handlers with such work: home move (30 min), merge and its
// siblings (two git syncs, a push and a gate run). A ResponseWriter that cannot do it is ignored.
func extendWriteDeadline(w http.ResponseWriter, bound time.Duration) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(bound + longHandlerMargin))
}

// recoverHandlers turns a panic in a handler into a 500 with the common error body and a
// reported (alerted) panic; net/http alone would only log it and drop the connection.
// http.ErrAbortHandler is how a handler stops a response on purpose and passes through.
func recoverHandlers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(v)
			}
			safego.Panicked("http handler", v)
			// Headers may be sent already (a stream); then the write below is a no-op.
			writeErr(w, http.StatusInternalServerError, errors.New("internal error"))
		}()
		next.ServeHTTP(w, r)
	})
}
