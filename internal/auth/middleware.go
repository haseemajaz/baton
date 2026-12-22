package auth

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"path"
	"strings"
)

// DefaultPublicPaths are browser paths that need Access but no Baton
// session: the login page and the static files it and an installed app load (no data in them). An entry ending in
// "/" is a prefix.
var DefaultPublicPaths = []string{"/login", "/assets/", "/favicon.svg",
	"/manifest.json", "/icon-192.png", "/icon-512.png", "/icon-maskable-512.png", "/apple-touch-icon.png"}

// HealthPath is the only path served without any identity.
const HealthPath = "/healthz"

type ctxKey struct{}

// IdentityFrom returns the Access identity the middleware verified.
func IdentityFrom(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(ctxKey{}).(Identity)
	return id, ok
}

// WithIdentity returns ctx carrying id (for tests of downstream handlers).
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

type routeClass int

const (
	classBrowser routeClass = iota
	classAuth
	classSat
)

func (c routeClass) String() string {
	switch c {
	case classAuth:
		return "auth"
	case classSat:
		return "sat"
	}
	return "browser"
}

func classify(p string, public []string) (routeClass, bool) {
	if p == "" {
		p = "/"
	}
	p = path.Clean(p)
	switch {
	case p == "/api/sat" || strings.HasPrefix(p, "/api/sat/"):
		return classSat, false
	case p == "/auth" || strings.HasPrefix(p, "/auth/"):
		return classAuth, false
	}
	for _, pp := range public {
		if p == pp || (strings.HasSuffix(pp, "/") && strings.HasPrefix(p, pp)) {
			return classBrowser, true
		}
	}
	return classBrowser, false
}

// Gate is what vouches for a request before (or instead of) Cloudflare Access (server.identity, T-54).
type Gate struct {
	// Access verifies the Cloudflare Access assertion (identity "access"); nil in passkey mode.
	Access *Access
	// Owner is the identity of a live Baton session in passkey mode (server.allowed_email): the name in audit
	// entries, "who" fields and alerts. Ignored when Access is set.
	Owner string
	// TrustedProxy is the IP whose X-Forwarded-For is logged (ClientIP); "" = none.
	TrustedProxy string
	// Log receives denials (nil = slog.Default()).
	Log *slog.Logger
}

func (g Gate) log() *slog.Logger {
	if g.Log != nil {
		return g.Log
	}
	return slog.Default()
}

// Middleware is MiddlewareFor with Cloudflare Access (identity "access").
func Middleware(a *Access, st *Store, publicPaths []string) func(http.Handler) http.Handler {
	return MiddlewareFor(Gate{Access: a}, st, publicPaths)
}

// MiddlewareFor enforces the server role's login.
//
// With Access (g.Access set):
//   - every request needs a valid Cloudflare Access identity (403 otherwise),
//     except GET /healthz;
//   - /api/sat/* needs the satellite's service identity (the device token
//     is checked by the satellite handlers);
//   - /auth/* needs the owner's email identity; its handlers decide which need
//     a session;
//   - everything else needs the email identity plus a Baton session.
//
// Without Access (passkey mode, g.Owner set): the Baton session is the identity.
//   - /api/sat/* passes with no identity: the device token is the credential;
//   - /auth/* passes; with a live session it carries the owner identity;
//   - everything else needs a live session and then carries the owner identity.
//
// In both modes a missing session gives 401 JSON for /api/* and writes and a
// redirect to /login for pages; publicPaths are exempt from the session only.
// A Gate with neither Access nor Owner refuses everything but /healthz.
// The verified Identity is put in the request context (IdentityFrom).
func MiddlewareFor(g Gate, st *Store, publicPaths []string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == HealthPath && r.URL.RawQuery == "" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
				next.ServeHTTP(w, r)
				return
			}
			// Classify the decoded and the escaped path; they must agree, so an
			// encoded slash or dot cannot move a request between classes.
			class, public := classify(r.URL.Path, publicPaths)
			eclass, epublic := classify(r.URL.EscapedPath(), publicPaths)
			if class != eclass || public != epublic {
				denyJSON(w, http.StatusForbidden, "forbidden")
				return
			}
			var id Identity
			switch {
			case g.Access != nil:
				v, err := g.Access.Verify(r)
				if err != nil {
					// The path is not logged: an enrolment URL carries a token.
					g.log().Info("access denied", "class", class.String(), "method", r.Method, "reason", err.Error(), "client", ClientIP(r, g.TrustedProxy))
					denyJSON(w, http.StatusForbidden, "forbidden")
					return
				}
				id = v
				if !accessAllows(class, id) {
					denyJSON(w, http.StatusForbidden, "forbidden")
					return
				}
			case g.Owner != "":
				switch class {
				case classSat:
					// No identity: the satellite handlers check the device token.
					next.ServeHTTP(w, r)
					return
				case classAuth:
					if _, sess, ok := st.sessionOf(r); ok {
						id = Identity{Email: g.Owner, LoginMethod: sess.Method, PasskeyAt: sess.PasskeyAt}
					}
					next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), id)))
					return
				}
				id = Identity{Email: g.Owner}
			default:
				denyJSON(w, http.StatusForbidden, "forbidden")
				return
			}
			if class == classBrowser && !public {
				cookie, sess, ok := st.sessionOf(r)
				if !ok {
					api := strings.HasPrefix(path.Clean(r.URL.Path), "/api/")
					if api || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
						// The path is not logged (a token could be in it); a page view only redirects to /login.
						g.log().Debug("auth: no session", "method", r.Method, "client", ClientIP(r, g.TrustedProxy))
						denyJSON(w, http.StatusUnauthorized, errNoSession.Error())
						return
					}
					http.Redirect(w, r, "/login", http.StatusSeeOther)
					return
				}
				id.LoginMethod = sess.Method
				id.PasskeyAt = sess.PasskeyAt
				if isStream(r) {
					ctx, cancel := st.watchSession(r.Context(), cookie)
					defer cancel()
					r = r.WithContext(ctx)
				}
			} else if g.Access == nil && class == classBrowser {
				// A public path in passkey mode vouches for no one.
				id = Identity{}
			}
			next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), id)))
		})
	}
}

// accessAllows reports whether the Access identity may use the route class: the service token only the
// satellite routes, the owner's email everything else.
func accessAllows(class routeClass, id Identity) bool {
	if class == classSat {
		return id.Service
	}
	return !id.Service && id.Email != ""
}

// ClientIP is the request's client address for log lines: the TCP peer, or the last X-Forwarded-For entry
// when the peer is the trusted proxy (server.trusted_proxy). It is never used for a decision.
func ClientIP(r *http.Request, trustedProxy string) string {
	peer := r.RemoteAddr
	if h, _, err := net.SplitHostPort(peer); err == nil {
		peer = h
	}
	if trustedProxy == "" || peer != trustedProxy {
		return peer
	}
	parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	last := strings.TrimSpace(parts[len(parts)-1])
	if net.ParseIP(last) == nil {
		return peer
	}
	return last
}

// isStream reports a long-lived response: the UI's event stream.
func isStream(r *http.Request) bool {
	return path.Clean(r.URL.Path) == "/api/events" || strings.Contains(r.Header.Get("Accept"), "text/event-stream")
}

func denyJSON(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
