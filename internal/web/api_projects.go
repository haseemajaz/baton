package web

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/gate"
	"baton/internal/gitsync"
	"baton/internal/projects"
	"baton/internal/satellite"
)

type proposalJSON struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	Project   string `json:"project"`
	Title     string `json:"title"`
	Check     string `json:"check"`
	Severity  string `json:"severity"`
	Detail    string `json:"detail"`
	Created   string `json:"created"`
}

type newProjectJSON struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Path       string   `json:"path"`
	Profile    string   `json:"profile"`
	Stack      []string `json:"stack"`
	HasGit     bool     `json:"has_git"`
	Discovered string   `json:"discovered"`
}

func severity(p int) string {
	switch p {
	case 1:
		return "high"
	case 2:
		return "medium"
	}
	return "low"
}

func (s *Server) projectNames() map[string]string {
	list, _ := projects.List(s.DB, projects.Filter{})
	m := make(map[string]string, len(list))
	for _, p := range list {
		m[p.ID] = p.Name
	}
	return m
}

func (s *Server) needsYou(w http.ResponseWriter, _ *http.Request) {
	ds, err := s.decisions()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	names := s.projectNames()
	props := []proposalJSON{}
	if s.Audit != nil {
		ps, err := s.Audit.ListOpen("")
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		for _, p := range ps {
			props = append(props, proposalJSON{
				ID: strconv.FormatInt(p.ID, 10), ProjectID: p.ProjectID, Project: names[p.ProjectID],
				Title: p.Title, Check: p.Check, Severity: severity(p.Priority), Detail: p.Body,
				Created: p.Created.UTC().Format(time.RFC3339),
			})
		}
	}
	n := projects.TrackNew
	fresh, err := projects.List(s.DB, projects.Filter{Track: &n})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	np := make([]newProjectJSON, 0, len(fresh))
	for _, p := range fresh {
		np = append(np, newProjectJSON{ID: p.ID, Name: p.Name, Path: p.Path, Profile: p.Profile,
			Stack: nonNil(gate.Detect(p.Path)), HasGit: p.Git, Discovered: s.updatedAt(p.ID)})
	}
	tracked, err := s.tracked()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	reviews, err := s.reviews(tracked)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	sessions, err := s.sessions(s.now())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"decisions": ds, "proposals": props, "new_projects": np,
		"waiting": waiting(sessions), "reviews": reviews})
}

func (s *Server) updatedAt(id string) string {
	var ts int64
	_ = s.DB.QueryRow(`SELECT updated_at FROM projects WHERE id = ?`, id).Scan(&ts)
	return time.Unix(ts, 0).UTC().Format(time.RFC3339)
}

func (s *Server) proposalAction(w http.ResponseWriter, r *http.Request) {
	if s.Audit == nil {
		writeErr(w, http.StatusNotFound, errors.New("audit not available"))
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("bad proposal id"))
		return
	}
	switch r.PathValue("action") {
	case "accept":
		item, err := s.Audit.Accept(id)
		if err != nil {
			writeErr(w, errCode(err), err)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "item": item})
	case "dismiss":
		if err := s.Audit.Dismiss(id); err != nil {
			writeErr(w, errCode(err), err)
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	default:
		writeErr(w, http.StatusNotFound, errors.New("unknown action"))
	}
}

// lockedChecks always block and cannot be switched off.
var lockedChecks = map[string]bool{"gitleaks": true, "tls": true}

func (s *Server) policy(p projects.Project) []map[string]any {
	set := map[string]bool{}
	rows, err := s.DB.Query(`SELECT check_name, blocking FROM gate_policy WHERE project_id = ?`, p.ID)
	if err == nil {
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var n string
			var b bool
			if rows.Scan(&n, &b) == nil {
				set[n] = b
			}
		}
	}
	out := []map[string]any{}
	seen := map[string]bool{}
	for _, c := range gate.Plan(p.Path, gate.ModeFull, nil, nil) {
		if seen[c.Name] {
			continue
		}
		seen[c.Name] = true
		out = append(out, map[string]any{"check": c.Name, "blocking": lockedChecks[c.Name] || set[c.Name], "locked": lockedChecks[c.Name]})
	}
	return out
}

func (s *Server) gateRuns(p projects.Project, limit int) []map[string]any {
	rows, err := s.DB.Query(`SELECT ts, check_name, ok, blocking, skipped FROM gate_runs WHERE project_id = ? ORDER BY ts DESC, id LIMIT 400`, p.ID)
	if err != nil {
		return []map[string]any{}
	}
	defer func() { _ = rows.Close() }()
	type run struct {
		ts            int64
		failed        []string
		warn, blocked bool
	}
	var runs []*run
	for rows.Next() {
		var ts int64
		var name string
		var ok, blocking, skipped bool
		if rows.Scan(&ts, &name, &ok, &blocking, &skipped) != nil {
			continue
		}
		if len(runs) == 0 || runs[len(runs)-1].ts != ts {
			if len(runs) == limit {
				break
			}
			runs = append(runs, &run{ts: ts})
		}
		cur := runs[len(runs)-1]
		if !ok && !skipped {
			cur.failed = append(cur.failed, name)
			if blocking {
				cur.blocked = true
			} else {
				cur.warn = true
			}
		}
	}
	out := []map[string]any{}
	for _, r := range runs {
		res := "pass"
		if r.blocked {
			res = "fail"
		} else if r.warn {
			res = "warn"
		}
		out = append(out, map[string]any{"ts": time.Unix(r.ts, 0).UTC().Format(time.RFC3339), "result": res, "duration_ms": 0, "failed": nonNil(r.failed)})
	}
	return out
}

func (s *Server) projectDetail(w http.ResponseWriter, r *http.Request) {
	if mp, ok := s.macProject(r.PathValue("id")); ok {
		s.macProjectDetail(w, mp)
		return
	}
	p, err := projects.Get(s.DB, r.PathValue("id"))
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	sum := s.summaries([]projects.Project{p}, s.now())[0]
	var br any
	if p.BrainNote != "" {
		text, updated, err := s.Vault.Status(p.BrainNote)
		if err == nil {
			br = map[string]any{"note": p.BrainNote, "status_excerpt": excerpt(text, 600), "updated": strPtr(updated)}
		}
	}
	out := map[string]any{
		"project":   projectDetailJSON{summaryJSON: sum, Path: p.Path, Tracked: p.Track == projects.TrackTracked},
		"brain":     br,
		"policy":    s.policy(p),
		"gate_runs": s.gateRuns(p, 10),
	}
	if sum.Home != "" {
		out["home"] = sum.Home
		out["upload"], out["sync"] = s.homeDetail(p.ID, sum.Home)
		if sum.Home == "server" {
			// The Forgejo repo the project lives in (<owner>/<name>): adopted
			// repos keep their own org, created ones are in the server's.
			if h, err := satellite.GetHome(s.DB, p.ID); err == nil && h.ForgejoRepo != "" {
				out["repo"] = h.ForgejoRepo
				out["base_branch"] = h.BaseBranch
			}
		}
		if s.Cfg.Role == config.RoleServer && sum.Home == "server" {
			h, err := satellite.GetHome(s.DB, p.ID)
			if err != nil {
				s.warn("project home", err)
			}
			out["dispatch_hold"] = err != nil || h.DispatchHold
		}
	}
	if s.Cfg.Role == config.RoleServer || s.Cfg.Role == config.RoleSatellite {
		out["home_actions"] = s.homeActions(p)
	}
	writeJSON(w, out)
}

// dispatchHold holds or releases the automatic dispatch of a server-homed
// project's agents (server role). It is a browser route: the auth
// middleware refuses device tokens on it, and allowing agents needs a
// session signed in with a passkey (see allowAgents), so only the owner can
// make a moved project's agents run on the VM.
func (s *Server) dispatchHold(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Hold *bool `json:"hold"`
	}
	if err := readJSON(r, &req); err != nil || req.Hold == nil {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"hold": true|false}`))
		return
	}
	// Before the project is looked up: a session without a passkey (to allow) or without the owner's
	// identity (to hold) learns nothing.
	var who string
	var ok bool
	if *req.Hold {
		who, ok = s.who(r)
		if !ok {
			writeErr(w, http.StatusForbidden, errNotOwner)
		}
	} else {
		who, ok = s.allowFresh(w, r, "dispatch_hold", "allowing agents")
	}
	if !ok {
		return
	}
	p, err := projects.Get(s.DB, r.PathValue("id"))
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	if status, err := s.setDispatchHold(p, *req.Hold, who); err != nil {
		writeErr(w, status, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "dispatch_hold": *req.Hold})
}

// homeOf names where a project lives (server and satellite roles): server
// when it is homed on the server, else this machine: local on the server,
// mac on a satellite. "" in the local role.
func (s *Server) homeOf(projectID string) string {
	if s.Cfg.Role != config.RoleServer && s.Cfg.Role != config.RoleSatellite {
		return ""
	}
	h, err := satellite.GetHome(s.DB, projectID)
	switch {
	case err != nil:
		s.warn("project home", err)
	case h.Home == satellite.HomeServer:
		return "server"
	}
	if s.Cfg.Role == config.RoleServer {
		return "local"
	}
	return "mac"
}

type syncJSON struct {
	Ahead  int     `json:"ahead"`
	Behind int     `json:"behind"`
	Paused bool    `json:"paused"`
	Reason string  `json:"reason"`
	At     *string `json:"at"`
}

// homeDetail returns the upload switch and, for a server-homed project on
// the server, its Forgejo sync state (nil otherwise).
func (s *Server) homeDetail(projectID, home string) (bool, *syncJSON) {
	h, err := satellite.GetHome(s.DB, projectID)
	if err != nil {
		s.warn("project home", err)
	}
	if s.Cfg.Role != config.RoleServer || home != "server" {
		return h.Upload, nil
	}
	st, err := gitsync.LoadState(s.DB, projectID)
	if err != nil {
		s.warn("sync state", err)
		return h.Upload, nil
	}
	return h.Upload, &syncJSON{Ahead: st.Ahead, Behind: st.Behind, Paused: st.Paused, Reason: st.Reason, At: rfc(st.At)}
}

func excerpt(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	cut := strings.LastIndexByte(s[:n], ' ')
	if cut < n/2 {
		cut = n
	}
	return s[:cut] + "..."
}

func (s *Server) projectAction(w http.ResponseWriter, r *http.Request) {
	p, err := projects.Get(s.DB, r.PathValue("id"))
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	switch r.PathValue("action") {
	case "track", "ignore":
		t := projects.TrackTracked
		if r.PathValue("action") == "ignore" {
			t = projects.TrackIgnored
		}
		if err := projects.SetTrack(s.DB, p.ID, t); err != nil {
			writeErr(w, errCode(err), err)
			return
		}
		_ = events.Record(s.DB, "backlog", p.ID, fmt.Sprintf("project %s %sed", p.Name, r.PathValue("action")))
	case "brain":
		var req struct {
			Note string `json:"note"`
		}
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if req.Note != "" {
			if _, _, err := s.Vault.Status(req.Note); err != nil && !errors.Is(err, brain.ErrInvalid) {
				// A note without a Status section is fine; a missing note is not.
				if strings.Contains(err.Error(), "no such file") {
					writeErr(w, http.StatusBadRequest, fmt.Errorf("note %s not found in the vault", req.Note))
					return
				}
			}
		}
		if err := projects.SetBrainNote(s.DB, p.ID, req.Note); err != nil {
			writeErr(w, errCode(err), err)
			return
		}
	case "policy":
		var req struct {
			Check    string `json:"check"`
			Blocking bool   `json:"blocking"`
		}
		if err := readJSON(r, &req); err != nil || req.Check == "" {
			writeErr(w, http.StatusBadRequest, errors.New("check is required"))
			return
		}
		if lockedChecks[req.Check] {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("%s always blocks", req.Check))
			return
		}
		if _, err := s.DB.Exec(`INSERT INTO gate_policy (project_id, check_name, blocking) VALUES (?,?,?)
			ON CONFLICT(project_id, check_name) DO UPDATE SET blocking = excluded.blocking`, p.ID, req.Check, req.Blocking); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	default:
		writeErr(w, http.StatusNotFound, errors.New("unknown action"))
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Server) knowledge(w http.ResponseWriter, _ *http.Request) {
	ps, err := s.tracked()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	notes, _ := s.Vault.ProjectNotes()
	out := make([]map[string]any, 0, len(ps))
	for _, p := range ps {
		row := map[string]any{"id": p.ID, "name": p.Name, "profile": p.Profile, "brain_note": strPtr(p.BrainNote),
			"status_excerpt": "", "updated": nil, "suggestions": []string{}}
		if p.BrainNote != "" {
			if text, updated, err := s.Vault.Status(p.BrainNote); err == nil {
				row["status_excerpt"], row["updated"] = excerpt(text, 400), strPtr(updated)
			}
		} else {
			name := p.Name
			if i := strings.LastIndexByte(name, '/'); i >= 0 {
				name = name[i+1:]
			}
			row["suggestions"] = nonNil(brain.Match(name, notes))
		}
		out = append(out, row)
	}
	writeJSON(w, map[string]any{"projects": out})
}
