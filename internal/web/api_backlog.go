package web

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/retro"
	"baton/internal/satellite"
)

var statusWord = map[backlog.Status]string{
	backlog.NeedsDecision: "needs_decision", backlog.Ready: "ready", backlog.InProgress: "in_progress",
	backlog.InReview: "in_review", backlog.Blocked: "blocked", backlog.Done: "done",
}

func parseStatusWord(w string) (backlog.Status, error) {
	for s, word := range statusWord {
		if word == w {
			return s, nil
		}
	}
	return actions.StatusFromWord(w)
}

type itemNote struct {
	Key  string `json:"key"`
	Text string `json:"text"`
}

type itemJSON struct {
	ProjectID string     `json:"project_id"`
	Project   string     `json:"project"`
	ID        string     `json:"id"`
	Kind      string     `json:"kind"`
	Title     string     `json:"title"`
	Status    string     `json:"status"`
	Priority  *string    `json:"priority"`
	Tags      []string   `json:"tags"`
	Owner     *string    `json:"owner"`
	Size      *string    `json:"size"`
	Notes     []itemNote `json:"notes"`
	Body      []string   `json:"body"`
	// Comments are the owner's comments, oldest first; Body is without them.
	Comments []backlog.Comment `json:"comments"`
	// DependsOn are the tasks the item names as its prerequisites ("After
	// T-1", "Depends: T-1"); WaitingFor those of them not Done yet. Baton
	// does not run an item while it waits.
	DependsOn  []string `json:"depends_on"`
	WaitingFor []string `json:"waiting_for"`
	// WaitingCycle: the item waits, through other unfinished tasks, for itself
	// (it will never run until someone edits the text).
	WaitingCycle bool `json:"waiting_cycle"`
	// Where and Command are set for items of a satellite's project (server
	// role): the device name and the newest command the owner queued for it.
	Where   string          `json:"where,omitempty"`
	Command *macCommandJSON `json:"command,omitempty"`
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func prioPtr(p int) *string {
	if p < 1 || p > 3 {
		return nil
	}
	s := fmt.Sprintf("p%d", p)
	return &s
}

func toItemJSON(p projects.Project, it backlog.Item, waiting []string, cycle bool) itemJSON {
	kind := "task"
	if it.Kind == backlog.KindDecision {
		kind = "decision"
	}
	notes := make([]itemNote, 0, len(it.Notes))
	for _, n := range it.Notes {
		notes = append(notes, itemNote{n.Key, n.Text})
	}
	tags := it.Tags
	if tags == nil {
		tags = []string{}
	}
	body, comments := backlog.SplitComments(it.Body)
	if body == nil {
		body = []string{}
	}
	if comments == nil {
		comments = []backlog.Comment{}
	}
	deps := it.Dependencies()
	if deps == nil {
		deps = []string{}
	}
	if waiting == nil {
		waiting = []string{}
	}
	return itemJSON{
		ProjectID: p.ID, Project: p.Name, ID: it.ID, Kind: kind, Title: it.Title,
		Status: statusWord[it.Status], Priority: prioPtr(it.Priority), Tags: tags,
		Owner: strPtr(it.Owner), Size: strPtr(it.Size), Notes: notes, Body: body, Comments: comments,
		DependsOn: deps, WaitingFor: waiting, WaitingCycle: cycle && len(waiting) > 0,
	}
}

// waitingFor returns the dependencies of item id in p that are not Done and
// whether they form a cycle (nil, false when the backlog cannot be read).
func waitingFor(p projects.Project, id string) ([]string, bool) {
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return nil, false
	}
	if it := doc.Find(id); it != nil {
		return doc.Waiting(it), doc.InCycle(it)
	}
	return nil, false
}

// errUntracked refuses writes to projects the owner has not tracked.
var errUntracked = errors.New("not tracked by baton; track it first (Settings, or `baton track <name>`)")

// writable resolves a project for a write: only tracked projects are
// written, and on a satellite none homed on the server (409: the server is
// the single writer of its backlog and runs its agents).
func (s *Server) writable(ref string) (projects.Project, error) {
	p, err := projects.Get(s.DB, ref)
	if err != nil {
		return p, err
	}
	if p.Track != projects.TrackTracked {
		return p, fmt.Errorf("project %s is %w", p.Name, errUntracked)
	}
	if err := satellite.RefuseHomed(s.DB, s.Cfg.Role, p); err != nil {
		return p, err
	}
	return p, nil
}

func (s *Server) tracked() ([]projects.Project, error) {
	t := projects.TrackTracked
	return projects.List(s.DB, projects.Filter{Track: &t})
}

func (s *Server) backlogList(w http.ResponseWriter, r *http.Request) {
	ps, err := s.tracked()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	only := ""
	if q := r.URL.Query().Get("project"); q != "" {
		if mp, ok := s.macProject(q); ok {
			ps, only = nil, mp.ID
		} else {
			p, err := projects.Get(s.DB, q)
			if err != nil {
				writeErr(w, errCode(err), err)
				return
			}
			ps, only = []projects.Project{p}, "-" // no Mac project matches "-"
		}
	}
	var st []backlog.Status
	if q := r.URL.Query().Get("status"); q != "" {
		v, err := parseStatusWord(q)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		st = append(st, v)
	}
	refs, _ := actions.List(ps, st...)
	items := make([]itemJSON, 0, len(refs))
	for _, ref := range refs {
		items = append(items, toItemJSON(ref.Project, ref.Item, ref.Waiting, ref.Cycle))
	}
	items = append(items, s.macItems(only, st)...)
	writeJSON(w, map[string]any{"items": items})
}

type newItemReq struct {
	Project  string   `json:"project"`
	Title    string   `json:"title"`
	Kind     string   `json:"kind"`
	Priority *string  `json:"priority"`
	Tags     []string `json:"tags"`
	Owner    *string  `json:"owner"`
	Size     *string  `json:"size"`
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (s *Server) addItem(w http.ResponseWriter, r *http.Request) {
	var req newItemReq
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if strings.TrimSpace(req.Title) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("title is required"))
		return
	}
	p, err := s.writable(req.Project)
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	prio := 0
	if pr := deref(req.Priority); len(pr) == 2 && pr[0] == 'p' && pr[1] >= '1' && pr[1] <= '3' {
		prio = int(pr[1] - '0')
	}
	owner, err := backlog.NormalizeOwner(deref(req.Owner), s.Cfg.Owner())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	it, err := actions.Add(s.deps(), p, backlog.Item{
		Kind: backlog.KindTask, Title: strings.TrimSpace(req.Title), Status: backlog.Ready,
		Priority: prio, Tags: req.Tags, Owner: owner, Size: deref(req.Size),
	})
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	w2, cyc := waitingFor(p, it.ID)
	writeJSON(w, map[string]any{"item": toItemJSON(p, it, w2, cyc)})
}

func (s *Server) moveItem(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Status string `json:"status"`
		Note   string `json:"note"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	to, err := parseStatusWord(req.Status)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if mp, ok := s.macProject(r.PathValue("project")); ok {
		s.queueMac(w, r, mp, satellite.CmdMove, satellite.CommandPayload{Item: r.PathValue("id"), To: to.Title(), Note: req.Note})
		return
	}
	p, err := s.writable(r.PathValue("project"))
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	it, err := actions.Move(s.deps(), p, r.PathValue("id"), to, req.Note, false)
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	w2, cyc := waitingFor(p, it.ID)
	writeJSON(w, map[string]any{"item": toItemJSON(p, it, w2, cyc)})
}

// commentItem adds the owner's comment to an item of any status; an agent reads it on its next run.
// Only the owner's browser identity may write one (agents read comments as the owner's word). For a
// Mac's project it is queued as a satellite command.
func (s *Server) commentItem(w http.ResponseWriter, r *http.Request) {
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	text, err := backlog.CleanComment(req.Text)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if mp, ok := s.macProject(r.PathValue("project")); ok {
		s.queueMac(w, r, mp, satellite.CmdComment, satellite.CommandPayload{Item: r.PathValue("id"), Note: text, At: s.now().Format(time.RFC3339)})
		return
	}
	p, err := s.writable(r.PathValue("project"))
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	it, err := actions.CommentAt(s.deps(), p, r.PathValue("id"), s.Cfg.Owner(), text, s.now())
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	slog.Info("item comment", "project", p.ID, "item", it.ID, "by", who)
	w2, cyc := waitingFor(p, it.ID)
	writeJSON(w, map[string]any{"item": toItemJSON(p, it, w2, cyc)})
}

// decide answers a decision. diff_sha256 (optional) is the hash the
// needs-you API served with the decision's diff; BeforeDecide applies a retro
// proposal only when the diff file still has it. A failed apply returns 422
// and leaves the decision open; a failed OnDecide (brain) returns ok with a
// warning, because the decision is already written.
func (s *Server) decide(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Answer     string `json:"answer"`
		DiffSHA256 string `json:"diff_sha256"`
	}
	if err := readJSON(r, &req); err != nil || strings.TrimSpace(req.Answer) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("answer is required"))
		return
	}
	if mp, ok := s.macProject(r.PathValue("project")); ok {
		s.queueMac(w, r, mp, satellite.CmdDecide, satellite.CommandPayload{Item: r.PathValue("id"), Answer: strings.TrimSpace(req.Answer)})
		return
	}
	p, err := s.writable(r.PathValue("project"))
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	d := s.deps()
	if s.BeforeDecide != nil {
		d.BeforeDecide = s.BeforeDecide(strings.TrimSpace(req.DiffSHA256))
	}
	it, err := actions.Decide(d, p, r.PathValue("id"), strings.TrimSpace(req.Answer))
	if err != nil && it.ID == "" {
		writeErr(w, errCode(err), err)
		return
	}
	resp := map[string]any{"ok": true}
	if err != nil {
		resp["warning"] = err.Error()
	}
	writeJSON(w, resp)
}

type decisionJSON struct {
	ProjectID      string   `json:"project_id"`
	Project        string   `json:"project"`
	ID             string   `json:"id"`
	Title          string   `json:"title"`
	Priority       *string  `json:"priority"`
	AgeDays        int      `json:"age_days"`
	Context        string   `json:"context"`
	Options        []string `json:"options"`
	Recommendation string   `json:"recommendation"`
	Diff           string   `json:"diff,omitempty"`
	// DiffSHA256 is the SHA-256 of the whole diff file; the UI sends it back
	// with the answer so the apply refuses a diff that changed since.
	DiffSHA256 string `json:"diff_sha256,omitempty"`
	// Where and Command: see itemJSON.
	Where   string          `json:"where,omitempty"`
	Command *macCommandJSON `json:"command,omitempty"`
}

// splitOptions turns "(a) x; (b) y" or "(a) x (b) y" into ["(a) x", "(b) y"].
func splitOptions(s string) []string {
	var out []string
	cur := strings.Builder{}
	next := byte('b') // only split on the next letter in sequence, so "f(x)" stays intact
	for i := 0; i < len(s); i++ {
		if s[i] == '(' && i+2 < len(s) && s[i+2] == ')' && s[i+1] == next && cur.Len() > 0 {
			out = append(out, strings.TrimRight(strings.TrimSpace(cur.String()), ";,"))
			cur.Reset()
			next++
		}
		cur.WriteByte(s[i])
	}
	if t := strings.TrimRight(strings.TrimSpace(cur.String()), ";,."); t != "" {
		out = append(out, t)
	}
	return out
}

func noteText(it backlog.Item, key string) string {
	for _, n := range it.Notes {
		if n.Key == key {
			return n.Text
		}
	}
	return ""
}

// readDiff resolves a Diff note with retro.DiffPath (the resolver Apply
// uses) and returns the text to show and the SHA-256 of the whole file; both
// are "" when the note is missing, refused or unreadable.
func (s *Server) readDiff(note string) (text, sha string) {
	if note == "" {
		return "", ""
	}
	p, err := retro.DiffPath(s.Cfg, note)
	if err != nil {
		return "", ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", ""
	}
	sha = retro.HashDiff(b)
	const max = 200_000
	if len(b) > max {
		return string(b[:max]) + "\n... (truncated)", sha
	}
	return string(b), sha
}

func (s *Server) itemAges() map[string]time.Time {
	evs, _ := events.List(s.DB, time.Time{}, 0)
	m := map[string]time.Time{}
	for _, e := range evs {
		if e.Kind != "item_added" {
			continue
		}
		id, _, _ := strings.Cut(e.Text, " ")
		m[e.ProjectID+"/"+id] = e.TS // newest first: keep overwriting to end with the oldest
	}
	return m
}

func (s *Server) decisions() ([]decisionJSON, error) {
	ps, err := s.tracked()
	if err != nil {
		return nil, err
	}
	refs, _ := actions.List(ps, backlog.NeedsDecision)
	ages := s.itemAges()
	now := s.now()
	out := make([]decisionJSON, 0, len(refs))
	for _, ref := range refs {
		it := ref.Item
		if it.Kind != backlog.KindDecision {
			continue
		}
		age := 0
		if t, ok := ages[ref.Project.ID+"/"+it.ID]; ok {
			age = int(now.Sub(t).Hours() / 24)
		}
		diff, sha := s.readDiff(noteText(it, backlog.KeyDiff))
		out = append(out, decisionJSON{
			ProjectID: ref.Project.ID, Project: ref.Project.Name, ID: it.ID, Title: it.Title,
			Priority: prioPtr(it.Priority), AgeDays: age,
			Context: noteText(it, backlog.KeyContext), Options: nonNil(splitOptions(noteText(it, backlog.KeyOptions))),
			Recommendation: noteText(it, backlog.KeyRecommendation), Diff: diff, DiffSHA256: sha,
		})
	}
	out = append(out, s.macDecisions()...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].AgeDays > out[j].AgeDays })
	return out, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
