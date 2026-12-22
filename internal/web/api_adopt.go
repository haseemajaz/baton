package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/gitsync"
)

// RepoAdopter adopts an existing Forgejo repo on the server (gitsync.Repos).
type RepoAdopter interface {
	Adopt(ctx context.Context, req gitsync.AdoptRequest) (gitsync.AdoptReport, error)
}

// errNeedPasskeyAdopt refuses an adoption from a session that did not sign in with a passkey: it
// gives a repo's history, and later agent work, a home on the VM.
var errNeedPasskeyAdopt = errors.New("adopting a repo needs a session signed in with a passkey: sign out and sign in again with your passkey")

// adoptTimeout bounds one adoption (Forgejo lookups, the clone and the first commit).
const adoptTimeout = 10 * time.Minute

// adoptBody is the body of POST /api/projects/adopt.
type adoptBody struct {
	Repo    string `json:"repo"`
	Confirm bool   `json:"confirm"`
	// Digest is the preview's digest the confirm carries: the server refuses when the repo no
	// longer matches what the owner saw.
	Digest string `json:"digest"`
}

// adoptProject is POST /api/projects/adopt {"repo": "owner/name", "confirm": false|true, "digest": "..."}
// (server role): the Projects view's "Adopt from Forgejo". Without confirm it only reads Forgejo
// and answers the report (what would happen, and the refusals); with confirm it clones the repo's
// default branch, registers the project with its agents held and creates BACKLOG.md as the plan
// says (gitsync.Repos.Adopt). It never creates, renames or deletes anything in Forgejo. Both
// need the owner's browser identity; confirming also needs a session signed in with a passkey.
func (s *Server) adoptProject(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Role != config.RoleServer {
		writeErr(w, http.StatusConflict, errors.New("adopting a Forgejo repo runs on the server"))
		return
	}
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	var req adoptBody
	if err := readJSON(r, &req); err != nil || strings.TrimSpace(req.Repo) == "" {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"repo": "owner/name", "confirm": false|true}`))
		return
	}
	if req.Confirm && strings.TrimSpace(req.Digest) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("confirming needs the digest of the preview you looked at: check the repo again first"))
		return
	}
	if s.Adopter == nil {
		writeErr(w, http.StatusNotImplemented, errors.New("adopting is not available in this process; run `baton home adopt` on the server"))
		return
	}
	if req.Confirm && !s.passkeySession(r) {
		_ = events.Record(s.DB, "home_adopt", "", fmt.Sprintf("adopting %s refused for %s: the session is not signed in with a passkey", cutStr(req.Repo, 80), who))
		writeErr(w, http.StatusForbidden, errNeedPasskeyAdopt)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), adoptTimeout)
	defer cancel()
	rep, err := s.Adopter.Adopt(ctx, gitsync.AdoptRequest{Repo: req.Repo, Apply: req.Confirm, Digest: req.Digest, Who: who})
	rep.Steps, rep.Refusals, rep.Warnings = nonNilStrings(rep.Steps), nonNilStrings(rep.Refusals), nonNilStrings(rep.Warnings)
	switch {
	case err == nil:
		writeJSON(w, rep)
	case errors.Is(err, gitsync.ErrAdoptRefused) && !req.Confirm:
		writeJSON(w, rep) // a preview shows its refusals
	case errors.Is(err, gitsync.ErrAdoptRefused):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		writeJSONBody(w, map[string]any{"error": err.Error(), "report": rep})
	case errors.Is(err, gitsync.ErrAdoptChanged):
		writeErr(w, http.StatusConflict, err)
	default:
		s.warn("adopt "+cutStr(req.Repo, 80), err)
		writeErr(w, http.StatusBadGateway, fmt.Errorf("adopting %s failed: %s", cutStr(req.Repo, 80), cutStr(err.Error(), 300)))
	}
}

// pendingMoves is GET /api/projects/pending-moves (server role): the home moves a Mac announced and has not
// finished, with whether each is stale (older than gitsync.PendingMoveTTL). They block adopting or moving
// the same repo until they finish, expire or are cancelled.
func (s *Server) pendingMoves(w http.ResponseWriter, _ *http.Request) {
	if s.Cfg.Role != config.RoleServer {
		writeErr(w, http.StatusConflict, errors.New("pending home moves are kept on the server"))
		return
	}
	list, err := gitsync.ListPendingMoves(s.DB, s.now())
	if err != nil {
		s.warn("pending moves", err)
		writeErr(w, http.StatusInternalServerError, errors.New("pending moves unavailable"))
		return
	}
	writeJSON(w, map[string]any{"moves": list, "ttl_minutes": int(gitsync.PendingMoveTTL / time.Minute)})
}

// cancelPendingMove is POST /api/projects/pending-moves/cancel {"key": "owner/name"}: it removes one
// pending home move (audited). Identity only: it removes something that is waiting, it starts and grants
// nothing, and the Mac that was mid-move is told "no home move" on its next call.
func (s *Server) cancelPendingMove(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Role != config.RoleServer {
		writeErr(w, http.StatusConflict, errors.New("pending home moves are kept on the server"))
		return
	}
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	var req struct {
		Key string `json:"key"`
	}
	if err := readJSON(r, &req); err != nil || strings.TrimSpace(req.Key) == "" {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"key": "owner/name"}`))
		return
	}
	m, err := gitsync.CancelMove(s.DB, req.Key, who, s.now())
	switch {
	case err == nil:
		writeJSON(w, m)
	case errors.Is(err, gitsync.ErrNoPendingMove):
		writeErr(w, http.StatusNotFound, err)
	case errors.Is(err, gitsync.ErrMoveCloning):
		writeErr(w, http.StatusConflict, err)
	case strings.Contains(err.Error(), "matches several"):
		writeErr(w, http.StatusBadRequest, err)
	default:
		s.warn("cancel pending move", err)
		writeErr(w, http.StatusInternalServerError, errors.New("could not cancel the move"))
	}
}

func cutStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
