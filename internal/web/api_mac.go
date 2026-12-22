package web

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/satellite"
)

// Server role: the projects homed on a satellite (the Mac), from what it
// sent (sat_state). They appear in the same lists as the server's own, under
// the id "<device>.<local id>", and every action on them becomes a
// satellite command the Mac applies with its own actions. Nothing of a
// Mac project is ever written here, and no code or diff comes from the Mac.

// macRole reports whether satellite projects are shown (server role).
func (s *Server) macRole() bool { return s.Cfg.Role == config.RoleServer }

// macProjects lists the satellites' projects (nil outside the server role
// or when unreadable: the server's own lists still answer).
func (s *Server) macProjects() []satellite.MacProject {
	if !s.macRole() {
		return nil
	}
	list, err := satellite.MacProjects(s.DB, s.Cfg)
	if err != nil {
		s.warn("satellite projects", err)
		return nil
	}
	return list
}

// macProject resolves a Mac project id (false for any other id or role).
func (s *Server) macProject(id string) (satellite.MacProject, bool) {
	if !s.macRole() {
		return satellite.MacProject{}, false
	}
	if _, _, ok := satellite.ParseMacProjectID(id); !ok {
		return satellite.MacProject{}, false
	}
	p, err := satellite.GetMacProject(s.DB, s.Cfg, id)
	if err != nil {
		return satellite.MacProject{}, false
	}
	return p, true
}

// macCommandJSON is the latest command for an item (or the project): what
// The owner asked, and whether the Mac applied it.
type macCommandJSON struct {
	ID      string  `json:"id"`
	Kind    string  `json:"kind"`
	Item    string  `json:"item,omitempty"`
	State   string  `json:"state"` // queued | applied | failed
	Result  string  `json:"result"`
	Created string  `json:"created"`
	Acked   *string `json:"acked"`
	// Waiting is true while the command is queued and the Mac is offline:
	// it is applied when the Mac is back.
	Waiting bool `json:"waiting"`
	// Running is true for a placement command the Mac took and has not
	// answered yet (a home move can push for a long time).
	Running bool `json:"running,omitempty"`
	// Preview and Move are the Mac's structured answers to a placement
	// command (placementCommand); lists carry only a one-line Result.
	Preview *satellite.PreviewReport `json:"preview,omitempty"`
	Move    *satellite.MoveOutcome   `json:"move,omitempty"`
}

func toMacCommand(c satellite.CommandState, online bool) *macCommandJSON {
	res := c.Result
	if satellite.PlacementKinds[c.Kind] {
		res = placementSummary(c.Kind, res)
	}
	return &macCommandJSON{ID: c.ID, Kind: c.Kind, Item: c.Payload.Item, State: c.State, Result: res,
		Created: rfcOr(c.Created), Acked: rfc(c.Acked), Waiting: c.State == satellite.CommandQueued && !online}
}

// deviceOnline is macOnline for a device id (no project row needed).
func (s *Server) deviceOnline(device string) bool {
	var seen int64
	if err := s.DB.QueryRow(`SELECT COALESCE(last_seen, 0) FROM devices WHERE id = ? AND COALESCE(revoked, 0) = 0`, device).Scan(&seen); err != nil || seen == 0 {
		return false
	}
	return satellite.DeviceOnline(time.Unix(seen, 0), s.now(), SatelliteOnline)
}

func (s *Server) macOnline(p satellite.MacProject) bool {
	return satellite.DeviceOnline(p.LastSeen, s.now(), SatelliteOnline)
}

// latestCommands maps item id to its newest command ("" = project-wide).
func (s *Server) latestCommands(p satellite.MacProject) map[string]*macCommandJSON {
	out := map[string]*macCommandJSON{}
	cmds, err := satellite.Commands(s.DB, p.Device, p.Key(), 200)
	if err != nil {
		s.warn("satellite commands", err)
		return out
	}
	online := s.macOnline(p)
	for _, c := range cmds { // newest first
		if _, seen := out[c.Payload.Item]; !seen {
			j := toMacCommand(c, online)
			s.placementPhase(j, c)
			out[c.Payload.Item] = j
		}
	}
	return out
}

// statusOfTitle maps a status title the Mac sent ("In progress") to its word.
func statusOfTitle(title string) (backlog.Status, string, bool) {
	for st, word := range statusWord {
		if st.Title() == title {
			return st, word, true
		}
	}
	return 0, "", false
}

func macItemJSON(p satellite.MacProject, ip satellite.ItemPayload, cmd *macCommandJSON) (itemJSON, backlog.Status, bool) {
	st, word, ok := statusOfTitle(ip.Status)
	if !ok {
		return itemJSON{}, 0, false
	}
	kind := "task"
	if strings.HasPrefix(ip.ID, "D-") {
		kind = "decision"
	}
	notes := make([]itemNote, 0, len(ip.Notes))
	for _, n := range ip.Notes {
		notes = append(notes, itemNote{n.Key, n.Text})
	}
	tags := ip.Tags
	if tags == nil {
		tags = []string{}
	}
	return itemJSON{ProjectID: p.ID, Project: p.Name, ID: ip.ID, Kind: kind, Title: ip.Title, Status: word,
		Priority: prioPtr(ip.Priority), Tags: tags, Owner: strPtr(ip.Owner), Size: strPtr(ip.Size), Notes: notes,
		Body: []string{}, Comments: []backlog.Comment{}, DependsOn: []string{}, WaitingFor: []string{}, Where: p.DeviceName, Command: cmd}, st, true
}

// macItems returns the Board items of the Mac projects (one project when
// only is set), with status in want when given.
func (s *Server) macItems(only string, want []backlog.Status) []itemJSON {
	var out []itemJSON
	for _, p := range s.macProjects() {
		if only != "" && p.ID != only {
			continue
		}
		cmds := s.latestCommands(p)
		for _, ip := range p.Items {
			it, st, ok := macItemJSON(p, ip, cmds[ip.ID])
			if !ok || (len(want) > 0 && !containsStatus(want, st)) {
				continue
			}
			out = append(out, it)
		}
	}
	return out
}

func containsStatus(list []backlog.Status, st backlog.Status) bool {
	for _, v := range list {
		if v == st {
			return true
		}
	}
	return false
}

func noteOf(ip satellite.ItemPayload, key string) string {
	for _, n := range ip.Notes {
		if n.Key == key {
			return n.Text
		}
	}
	return ""
}

// macDecisions returns the open decisions of the Mac projects.
func (s *Server) macDecisions() []decisionJSON {
	var out []decisionJSON
	for _, p := range s.macProjects() {
		cmds := s.latestCommands(p)
		for _, ip := range p.Items {
			st, _, ok := statusOfTitle(ip.Status)
			if !ok || st != backlog.NeedsDecision || !strings.HasPrefix(ip.ID, "D-") {
				continue
			}
			out = append(out, decisionJSON{ProjectID: p.ID, Project: p.Name, ID: ip.ID, Title: ip.Title,
				Priority: prioPtr(ip.Priority), Context: noteOf(ip, backlog.KeyContext),
				Options: nonNil(splitOptions(noteOf(ip, backlog.KeyOptions))), Recommendation: noteOf(ip, backlog.KeyRecommendation),
				Where: p.DeviceName, Command: cmds[ip.ID]})
		}
	}
	return out
}

// macSummary is a project card of a Mac project.
func (s *Server) macSummary(p satellite.MacProject) summaryJSON {
	sum := summaryJSON{ID: p.ID, Name: p.Name, Profile: p.Profile, Work: s.Cfg.IsWork(p.Profile) || p.SaysWork, Stack: []string{}, Status: "idle", Home: "mac",
		Where: p.DeviceName, TotalsOnly: p.TotalsOnly, Online: boolPtr(s.macOnline(p))}
	if sum.Profile == "" {
		sum.Profile = "private"
	}
	if !p.Updated.IsZero() {
		sum.LastActivity = rfc(p.Updated)
	}
	inReview := false
	for _, ip := range p.Items {
		st, _, ok := statusOfTitle(ip.Status)
		switch {
		case !ok:
		case st == backlog.NeedsDecision && strings.HasPrefix(ip.ID, "D-"):
			sum.Decisions++
		case st == backlog.InProgress && sum.Current == nil:
			sum.Current = &currentJSON{ID: ip.ID, Title: ip.Title, Progress: 0.5}
		case st == backlog.InReview:
			inReview = true
		}
	}
	for _, r := range p.Runs {
		if r.State == "running" {
			sum.Status, sum.Tool = "working", strPtr(r.Tool)
			break
		}
	}
	if sum.Status == "idle" && (inReview || (p.Gate != nil && !p.Gate.Passed)) {
		sum.Status = "review"
	}
	if p.Totals != nil {
		counts := map[string]int{}
		for title, n := range p.Totals.Counts {
			if _, word, ok := statusOfTitle(title); ok {
				counts[word] += n
			}
		}
		sum.Totals = &totalsJSON{Day: p.Totals.Day, USD: p.Totals.USD, Counts: counts}
		if p.TotalsOnly {
			sum.Decisions = counts["needs_decision"]
		}
	}
	return sum
}

func boolPtr(b bool) *bool { return &b }

type totalsJSON struct {
	Day    string         `json:"day"`
	USD    float64        `json:"usd"`
	Counts map[string]int `json:"counts"`
}

// macRunJSON is a Mac run as the API shows runs.
func macRunJSON(p satellite.MacProject, r satellite.RunPayload) runJSON {
	j := runJSON{ID: r.RunID, ProjectID: p.ID, Project: p.Name, ItemID: r.ItemID, Tool: r.Tool, Model: r.Model,
		State: r.State, Started: rfcOr(time.Unix(r.Started, 0)), USD: r.USD, Reason: r.Reason, Summary: r.Summary, Where: p.DeviceName,
		RetryOf: r.RetryOf}
	if r.Ended > 0 {
		j.Ended = rfc(time.Unix(r.Ended, 0))
	}
	return j
}

// macReviews are the Mac runs waiting for review (their item In review).
func (s *Server) macReviews() []reviewReadyJSON {
	var out []reviewReadyJSON
	for _, p := range s.macProjects() {
		for _, ip := range p.Items {
			if st, _, ok := statusOfTitle(ip.Status); !ok || st != backlog.InReview {
				continue
			}
			r := p.Run(ip.ID)
			if r == nil || r.State != "review" {
				continue
			}
			out = append(out, reviewReadyJSON{ProjectID: p.ID, Project: p.Name, ItemID: ip.ID, Title: ip.Title, USD: r.USD,
				Summary: r.Summary, Where: p.DeviceName})
		}
	}
	return out
}

// macReviewDetail is GET /api/reviews for a Mac run: metadata only. The
// diff stays on the Mac.
func (s *Server) macReviewDetail(w http.ResponseWriter, p satellite.MacProject, itemID string) {
	r := p.Run(itemID)
	if r == nil {
		writeErr(w, http.StatusNotFound, fmt.Errorf("%s %s: no run reported by %s", p.Name, itemID, p.DeviceName))
		return
	}
	files := make([]fileStatJSON, 0, len(r.Files))
	for _, f := range r.Files {
		files = append(files, fileStatJSON{Path: f.Path, Added: f.Added, Deleted: f.Deleted})
	}
	gates := ""
	if p.Gate != nil {
		var b strings.Builder
		for _, c := range p.Gate.Checks {
			fmt.Fprintf(&b, "%-7s %s\n", c.Status, c.Check)
		}
		gates = strings.TrimRight(b.String(), "\n")
	}
	writeJSON(w, map[string]any{"run": macRunJSON(p, *r), "files": files, "diff": "", "truncated": false, "gates": gates,
		"diff_on_mac": true, "where": p.DeviceName, "command": s.latestCommands(p)[itemID]})
}

// queueMac turns an action on a Mac project into a satellite command and
// answers with its state. The route is a browser route: the auth middleware
// lets only the owner's session reach it, never a device token.
func (s *Server) queueMac(w http.ResponseWriter, r *http.Request, p satellite.MacProject, kind string, pl satellite.CommandPayload) {
	if s.Sat == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("satellite commands are not available here"))
		return
	}
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	if p.TotalsOnly {
		writeErr(w, http.StatusConflict, fmt.Errorf("%s has uploads off: answer it on %s", p.Name, p.DeviceName))
		return
	}
	if pl.Item != "" && p.Item(pl.Item) == nil {
		writeErr(w, http.StatusNotFound, fmt.Errorf("%s: no item %s reported by %s", p.Name, pl.Item, p.DeviceName))
		return
	}
	id, reused, err := s.Sat.QueueCommand(p.Device, p.Key(), kind, pl)
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	audit := fmt.Sprintf("%s %s %s queued for %s by %s", p.Name, pl.Item, kind, p.DeviceName, who)
	if reused {
		audit = "" // the same action is already waiting: nothing new happened
	}
	s.answerQueued(w, id, p.DeviceName, s.macOnline(p), p.ID, audit)
}

// answerQueued answers with the command's state; audit "" records nothing
// (an identical command was already queued).
func (s *Server) answerQueued(w http.ResponseWriter, id, device string, online bool, projectID, audit string) {
	if audit != "" {
		_ = events.Record(s.DB, "sat_command", projectID, audit)
	}
	c, err := satellite.GetCommand(s.DB, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	msg := "queued for " + device
	if !online {
		msg += "; " + device + " is offline, it runs when " + device + " is back"
	}
	writeJSON(w, map[string]any{"ok": true, "queued": true, "command": toMacCommand(c, online), "message": msg})
}

// macDispatch pauses or resumes a satellite's dispatcher:
// POST /api/devices/{id}/dispatch/{action}.
func (s *Server) macDispatch(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	if action != "pause" && action != "resume" {
		writeErr(w, http.StatusNotFound, errors.New("unknown action"))
		return
	}
	if !s.macRole() || s.Sat == nil {
		writeErr(w, http.StatusNotFound, errors.New("no satellites here"))
		return
	}
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	device := r.PathValue("id")
	var name string
	var seen int64
	if err := s.DB.QueryRow(`SELECT COALESCE(name, id), COALESCE(last_seen, 0) FROM devices WHERE id = ? AND COALESCE(revoked, 0) = 0`, device).
		Scan(&name, &seen); err != nil {
		writeErr(w, http.StatusNotFound, fmt.Errorf("no paired device %s", device))
		return
	}
	id, reused, err := s.Sat.QueueCommand(device, device+"/", satellite.CmdDispatch, satellite.CommandPayload{Action: action})
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	online := seen > 0 && satellite.DeviceOnline(time.Unix(seen, 0), s.now(), SatelliteOnline)
	audit := fmt.Sprintf("dispatcher %s on %s queued by %s", action, name, who)
	if reused {
		audit = ""
	}
	s.answerQueued(w, id, name, online, "", audit)
}

// macCommands lists a Mac project's recent commands:
// GET /api/projects/{id}/commands.
func (s *Server) macCommandList(p satellite.MacProject) []*macCommandJSON {
	cmds, err := satellite.Commands(s.DB, p.Device, p.Key(), 20)
	if err != nil {
		s.warn("satellite commands", err)
	}
	online := s.macOnline(p)
	out := make([]*macCommandJSON, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, toMacCommand(c, online))
	}
	return out
}

// macProjectDetail is GET /api/projects/{id} for a Mac project.
func (s *Server) macProjectDetail(w http.ResponseWriter, p satellite.MacProject) {
	sum := s.macSummary(p)
	gateRuns := []map[string]any{}
	if p.Gate != nil {
		res, failed := "pass", []string{}
		for _, c := range p.Gate.Checks {
			if c.Status == "failed" {
				failed = append(failed, c.Check)
			}
		}
		switch {
		case !p.Gate.Passed:
			res = "fail"
		case len(failed) > 0:
			res = "warn"
		}
		gateRuns = append(gateRuns, map[string]any{"ts": rfcOr(time.Unix(p.Gate.At, 0)), "result": res, "duration_ms": 0, "failed": failed})
	}
	runs := make([]runJSON, 0, len(p.Runs))
	for _, r := range p.Runs {
		runs = append(runs, macRunJSON(p, r))
	}
	writeJSON(w, map[string]any{
		"project": projectDetailJSON{summaryJSON: sum, Path: "", Tracked: true},
		"brain":   nil, "policy": []map[string]any{}, "gate_runs": gateRuns,
		"home": "mac", "where": p.DeviceName, "online": s.macOnline(p), "upload": p.Upload,
		"device": p.Device, "runs": runs, "commands": s.macCommandList(p),
	})
}
