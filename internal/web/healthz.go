package web

import "net/http"

// HealthPath is the health check, served in the server and satellite roles.
// It answers without a Baton session (auth exempts exactly GET and HEAD of
// this path), so it says only whether Baton and its database answer: no
// version, counts or sync state for anyone who can reach the host name. What
// is behind it (runner, dispatcher, Telegram, Forgejo, sync) `baton health`
// checks from inside, where it needs no HTTP route.
const HealthPath = "/healthz"

// healthz reports {"status":"ok"} (200), or {"status":"error"} (503) when the
// database does not answer.
func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	code, status := http.StatusOK, "ok"
	if err := s.DB.Ping(); err != nil {
		code, status = http.StatusServiceUnavailable, "error"
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	writeJSONBody(w, map[string]string{"status": status})
}
