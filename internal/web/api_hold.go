package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/satellite"
)

// errNeedPasskeyAgents refuses a request to let agents run on the VM from a session that did not
// sign in with a passkey: a phished TOTP or recovery code must not be enough to give agents (and
// tasks filed from Telegram) authority to run.
var errNeedPasskeyAgents = errors.New("allowing agents to run on the server needs a session signed in with a passkey: sign out and sign in again with your passkey")

// passkeySession reports that the request's session signed in with a passkey.
func (s *Server) passkeySession(r *http.Request) bool { return s.Passkey != nil && s.Passkey(r) }

// allowAgents is the guard of everything that gives agents authority to run on the VM: the owner's
// browser identity in a session signed in with a passkey. It answers 403 and returns false when it
// is not; otherwise it returns who to audit. kind and what name the refused change in its audit event.
func (s *Server) allowAgents(w http.ResponseWriter, r *http.Request, kind, what string) (string, bool) {
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return "", false
	}
	if s.Cfg.Role == config.RoleServer && !s.passkeySession(r) {
		_ = events.Record(s.DB, kind, "", fmt.Sprintf("%s refused for %s: the session is not signed in with a passkey", what, who))
		writeErr(w, http.StatusForbidden, errNeedPasskeyAgents)
		return "", false
	}
	return who, true
}

// setDispatchHold holds or releases one server-homed project's agents and records the audit event.
// The status is the HTTP status of the error.
func (s *Server) setDispatchHold(p projects.Project, hold bool, who string) (int, error) {
	if s.homeOf(p.ID) != "server" || s.Cfg.Role != config.RoleServer {
		return http.StatusConflict, fmt.Errorf("%s is not homed on this server; its agents are not held here", p.Name)
	}
	if err := satellite.SetDispatchHold(s.DB, p.ID, hold); err != nil {
		return http.StatusInternalServerError, err
	}
	what := "allowed"
	if hold {
		what = "held"
	}
	_ = events.Record(s.DB, "dispatch_hold", p.ID, fmt.Sprintf("%s: agents %s by %s", p.Name, what, who))
	return http.StatusOK, nil
}

// maxBulkHold bounds one bulk request.
const maxBulkHold = 200

// holdResult is the outcome for one project of a bulk request.
type holdResult struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	OK           bool   `json:"ok"`
	DispatchHold *bool  `json:"dispatch_hold,omitempty"`
	Error        string `json:"error,omitempty"`
}

// dispatchHoldBulk is POST /api/projects/dispatch-hold {"ids": [...], "hold": true|false}: the
// Projects view's bulk "Allow agents" and "Hold agents" for server projects (server role). Allowing
// needs a session signed in with a passkey, like the single route; holding takes only the owner's
// browser identity (it removes authority). Every project gets a result and an audit event of its
// own; a project that is not homed on the server is refused without stopping the others.
func (s *Server) dispatchHoldBulk(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Role != config.RoleServer {
		writeErr(w, http.StatusConflict, errors.New("agents are held and allowed on the server"))
		return
	}
	var req struct {
		IDs  []string `json:"ids"`
		Hold *bool    `json:"hold"`
	}
	if err := readJSON(r, &req); err != nil || req.Hold == nil || len(req.IDs) == 0 {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"ids": ["..."], "hold": true|false}`))
		return
	}
	if len(req.IDs) > maxBulkHold {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("at most %d projects at a time", maxBulkHold))
		return
	}
	var who string
	if *req.Hold {
		var ok bool
		if who, ok = s.who(r); !ok {
			writeErr(w, http.StatusForbidden, errNotOwner)
			return
		}
	} else {
		var ok bool
		if who, ok = s.allowFresh(w, r, "dispatch_hold", "allowing agents"); !ok {
			return
		}
	}
	seen := map[string]bool{}
	out := []holdResult{}
	for _, id := range req.IDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		res := holdResult{ID: id, Name: id}
		p, err := projects.Get(s.DB, id)
		if err != nil {
			res.Error = err.Error()
			out = append(out, res)
			continue
		}
		res.Name = p.Name
		if _, err := s.setDispatchHold(p, *req.Hold, who); err != nil {
			res.Error = err.Error()
		} else {
			res.OK, res.DispatchHold = true, req.Hold
		}
		out = append(out, res)
	}
	writeJSON(w, map[string]any{"results": out})
}

// errStepUp refuses an autopilot switch from a session whose last passkey assertion is older than
// five minutes; the browser answers it with a passkey prompt (POST /auth/stepup/*) and retries.
var errStepUp = errors.New("step-up: confirm with your passkey again (a passkey check within the last 5 minutes is needed)")

// allowFresh is allowAgents plus a fresh passkey assertion: the guard of the autopilot's switches
// (autopilot on, auto-merge on, Telegram may create projects, resuming after Stop all). The refusal
// carries "step_up": true so the UI can prompt and retry.
func (s *Server) allowFresh(w http.ResponseWriter, r *http.Request, kind, what string) (string, bool) {
	who, ok := s.allowAgents(w, r, kind, what)
	if !ok {
		return "", false
	}
	if s.Cfg.Role == config.RoleServer && (s.PasskeyFresh == nil || !s.PasskeyFresh(r)) {
		_ = events.Record(s.DB, kind, "", fmt.Sprintf("%s refused for %s: no passkey assertion in the last 5 minutes", what, who))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": errStepUp.Error(), "step_up": true})
		return "", false
	}
	return who, true
}

// projectAgentWeb is POST /api/projects/{id}/agent-web {"allowed": true|false} (server role, a project
// homed on the server): whether the project's unattended runs may use WebFetch and WebSearch (default
// no, T-56). Allowing widens what an agent holding a token can be steered by, so it needs a session
// signed in with a passkey like allowing agents; turning it off needs only the owner's identity. Audited.
func (s *Server) projectAgentWeb(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Allowed *bool `json:"allowed"`
	}
	if err := readJSON(r, &req); err != nil || req.Allowed == nil {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"allowed": true|false}`))
		return
	}
	var who string
	var ok bool
	if *req.Allowed {
		who, ok = s.allowAgents(w, r, "agent_web", "allowing web tools for agents")
	} else if who, ok = s.who(r); !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
	}
	if !ok {
		return
	}
	p, err := projects.Get(s.DB, r.PathValue("id"))
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	if s.Cfg.Role != config.RoleServer || s.homeOf(p.ID) != "server" {
		writeErr(w, http.StatusConflict, fmt.Errorf("%s is not homed on this server; its agents' web tools are not set here", p.Name))
		return
	}
	if err := dispatch.SetAgentWeb(s.DB, p.ID, *req.Allowed, who, s.now()); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	word := map[bool]string{true: "allowed", false: "withheld"}[*req.Allowed]
	_ = events.Record(s.DB, "agent_web", p.ID, fmt.Sprintf("%s: web tools (WebFetch, WebSearch) %s for unattended runs by %s", p.Name, word, who))
	writeJSON(w, map[string]any{"ok": true, "agent_web": *req.Allowed})
}
