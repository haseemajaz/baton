package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/satellite"
)

// Home move and uploads from the Mac's own UI (satellite role; uploads
// also in the local role). The server role answers 409: both act on the
// Mac's repo and settings, so they run there.

// homeMoveTimeout bounds a move started from the browser (push + clone).
const homeMoveTimeout = satellite.MoveTimeout

// homePreviewJSON is the preview as the Mac's own endpoint answers it and as
// a home_preview command reports it (satellite.PreviewReport).
type homePreviewJSON = satellite.PreviewReport

// homeActionsJSON tells the UI which home buttons to show for a project.
type homeActionsJSON struct {
	// CanMove: the move button is shown (satellite role, not yet on the
	// server, not a work project); the preview still lists refusals.
	CanMove bool `json:"can_move"`
	// MoveNote says why the move is not offered here ("" when it is).
	MoveNote    string `json:"move_note"`
	MoveCommand string `json:"move_command"`
	WorkProfile bool   `json:"work_profile"`
	// CanSetUpload: the upload switch is shown (work project, not the server).
	CanSetUpload bool `json:"can_set_upload"`
	Upload       bool `json:"upload"`
}

func homeCommand(p projects.Project) string { return satellite.HomeCommand(p.Name) }

// homeActions describes the home buttons for p in this role.
func (s *Server) homeActions(p projects.Project) homeActionsJSON {
	h, err := satellite.GetHome(s.DB, p.ID)
	if err != nil {
		s.warn("project home", err)
	}
	return s.homeActionsOf(p, h)
}

// homeActionsOf is homeActions for a home row the caller already read.
func (s *Server) homeActionsOf(p projects.Project, h satellite.ProjectHome) homeActionsJSON {
	out := homeActionsJSON{MoveCommand: homeCommand(p), WorkProfile: s.Cfg.IsWork(p.Profile), Upload: h.Upload}
	out.CanSetUpload = out.WorkProfile && s.Cfg.Role != config.RoleServer
	switch {
	case s.Cfg.Role == config.RoleServer:
		out.MoveNote = "home moves start on the Mac"
	case s.Cfg.Role != config.RoleSatellite:
		out.MoveNote = "this machine is not connected to a server: add it as a device first"
	case h.Home == satellite.HomeServer:
		out.MoveNote = "already homed on the server"
	case out.WorkProfile:
		out.MoveNote = "work projects stay on the Mac"
	case s.Mover == nil:
		out.MoveNote = "home moves are not available in this process; run " + homeCommand(p)
	default:
		out.CanMove = true
	}
	return out
}

// homeProject loads the project of a home route and refuses the server role.
func (s *Server) homeProject(w http.ResponseWriter, r *http.Request, what string) (projects.Project, bool) {
	if s.Cfg.Role == config.RoleServer {
		writeErr(w, http.StatusConflict, fmt.Errorf("%s runs on the Mac: open its Baton or run `baton home %s` there", what, what))
		return projects.Project{}, false
	}
	p, err := projects.Get(s.DB, r.PathValue("id"))
	if err != nil {
		writeErr(w, errCode(err), err)
		return projects.Project{}, false
	}
	return p, true
}

// mover returns the Mover or answers 409 when this role cannot move.
func (s *Server) mover(w http.ResponseWriter, p projects.Project) (*satellite.Mover, bool) {
	if s.Cfg.Role != config.RoleSatellite || s.Mover == nil {
		writeErr(w, http.StatusConflict, fmt.Errorf("%s cannot move from here: %s", p.Name, s.homeActions(p).MoveNote))
		return nil, false
	}
	return s.Mover, true
}

func toPreviewJSON(pv satellite.Preview) homePreviewJSON { return satellite.NewPreviewReport(pv) }

// previewDigest hashes what a preview shows (remote, target, branches, skipped, refusals).

func moveOpts(create bool) []satellite.MoveOption { return satellite.MoveOptions(create) }

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// homePreview is POST /api/projects/{id}/home/preview: what a move would
// push and why it would be refused. It changes nothing.
func (s *Server) homePreview(w http.ResponseWriter, r *http.Request) {
	if mp, ok := s.macProject(r.PathValue("id")); ok {
		s.macHomePreview(w, r, mp)
		return
	}
	p, ok := s.homeProject(w, r, "move")
	if !ok {
		return
	}
	m, ok := s.mover(w, p)
	if !ok {
		return
	}
	var req struct {
		Create bool `json:"create"`
	}
	// The body is optional (older clients send none).
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, errors.New("invalid JSON body"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	pv, err := m.Preview(ctx, p, moveOpts(req.Create)...)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, toPreviewJSON(pv))
}

// homeMove is POST /api/projects/{id}/home/move {"confirm": true}: the move
// `baton home move --yes` does, after the preview was shown. The move
// itself re-checks the preview. It runs detached from the request (a
// closed tab must not cut a push or clone short) and one at a time.
func (s *Server) homeMove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Confirm bool   `json:"confirm"`
		Preview string `json:"preview"`
		// Create: make a new repo even if the project's remote names an
		// existing one to adopt (the preview was made with the same flag).
		Create bool `json:"create"`
	}
	if err := readJSON(r, &req); err != nil || !req.Confirm || req.Preview == "" {
		writeErr(w, http.StatusBadRequest, errors.New(`a home move needs {"confirm": true, "preview": "<digest>"} from the preview`))
		return
	}
	if mp, ok := s.macProject(r.PathValue("id")); ok {
		s.macHomeMove(w, r, mp, req.Preview, req.Create)
		return
	}
	p, ok := s.homeProject(w, r, "move")
	if !ok {
		return
	}
	m, ok := s.mover(w, p)
	if !ok {
		return
	}
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	if !m.TryLock(p.ID) {
		writeErr(w, http.StatusConflict, errors.New("a home move is already running; wait for it to finish"))
		return
	}
	defer m.Unlock()
	extendWriteDeadline(w, homeMoveTimeout)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), homeMoveTimeout)
	defer cancel()
	// One preview only: Move carries out the one the owner confirmed (its digest) or moves nothing.
	pv, res, err := m.Move(ctx, p, append(moveOpts(req.Create), satellite.ExpectDigest(req.Preview))...)
	if errors.Is(err, satellite.ErrPreviewChanged) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		writeJSONBody(w, map[string]any{"error": "the project changed since the preview; check the new preview and confirm again", "preview": toPreviewJSON(pv)})
		return
	}
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, satellite.ErrMoveRefused) {
			code = http.StatusConflict
		}
		_ = events.Record(s.DB, "home", p.ID, fmt.Sprintf("home move of %s by %s failed: %s", p.Name, who, oneLineMsg(err.Error(), 300)))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		writeJSONBody(w, map[string]any{"error": err.Error(), "preview": toPreviewJSON(pv)})
		return
	}
	_ = events.Record(s.DB, "home", p.ID, fmt.Sprintf("%s moved to the server as %s by %s", p.Name, res.Key, who))
	for _, warn := range res.Warnings {
		_ = events.Record(s.DB, "home", p.ID, fmt.Sprintf("%s moved to the server as %s: %s", p.Name, res.Key, oneLineMsg(warn, 700)))
	}
	writeJSON(w, map[string]any{"ok": true, "key": res.Key, "server_project_id": res.ProjectID, "warnings": nonNilStrings(res.Warnings),
		"message": fmt.Sprintf("%s is now homed on the server as %s; its backlog is written there", p.Name, res.Key)})
}

// homeUpload is POST /api/projects/{id}/home/upload {"on": bool}: metadata
// uploads of a work project on or off (`baton home upload`).
func (s *Server) homeUpload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On *bool `json:"on"`
	}
	if err := readJSON(r, &req); err != nil || req.On == nil {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"on": true|false}`))
		return
	}
	if mp, ok := s.macProject(r.PathValue("id")); ok {
		s.macHomeUpload(w, r, mp, *req.On)
		return
	}
	p, ok := s.homeProject(w, r, "upload")
	if !ok {
		return
	}
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	if err := satellite.SetUpload(s.DB, s.Cfg, p, *req.On); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	msg := p.Name + ": metadata uploads on (items without paths or code, runs, gates)"
	if !*req.On {
		msg = p.Name + ": uploads off, only totals leave this Mac"
	}
	_ = events.Record(s.DB, "home", p.ID, msg+" (by "+who+")")
	writeJSON(w, map[string]any{"ok": true, "upload": *req.On, "message": msg})
}

func oneLineMsg(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n]
	}
	return s
}
