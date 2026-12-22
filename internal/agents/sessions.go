package agents

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/state"
	"baton/internal/usage"
)

// Tool names stored in agent_sessions.tool.
const (
	ToolClaude = "claude"
	ToolCodex  = "codex"
)

// Session states. Idle is derived (waiting longer than IdleAfter) and so is
// ended for sessions without activity for EndedAfter.
const (
	StateWorking  = "working"
	StateWaiting  = "waiting"
	StateApproval = "approval"
	StateIdle     = "idle"
	StateEnded    = "ended"
)

const (
	IdleAfter  = 30 * time.Minute
	EndedAfter = 2 * time.Hour
)

// HookEvent is one sanitised session event, from a Claude Code hook or
// derived from a Codex rollout line. Event uses the Claude hook names.
type HookEvent struct {
	TS               time.Time
	Event            string
	Tool             string // claude (default) | codex
	Session          string
	Cwd              string
	ToolName         string
	NotificationType string
	Model            string
	TranscriptPath   string
	Action           string // short last action, at most 120 chars
	Target           string // brain note path or search scope
}

// editTools start editing files; the first use per session records an event.
var editTools = map[string]bool{"Edit": true, "Write": true, "MultiEdit": true, "NotebookEdit": true, "apply_patch": true}

// transition returns the state an event moves a session to, or "" for none.
func transition(e HookEvent) string {
	switch e.Event {
	case "SessionStart", "Stop":
		return StateWaiting
	case "UserPromptSubmit", "PreToolUse", "PostToolUse":
		return StateWorking
	case "PermissionRequest":
		return StateApproval
	case "Notification":
		if strings.Contains(e.NotificationType, "permission") {
			return StateApproval
		}
	case "SessionEnd":
		return StateEnded
	}
	return ""
}

// Apply records one event: it moves the session's state, stores the last
// action and model, and records brain use and the first edit of a session.
func Apply(db *state.DB, ev HookEvent, resolve func(cwd string) (projectID, itemID string)) error {
	p, item := "", ""
	if resolve != nil && ev.Cwd != "" {
		p, item = resolve(ev.Cwd)
	}
	edits := newEditTracker()
	if err := applyEvent(db, ev, p, item, edits); err != nil {
		return err
	}
	edits.record(db)
	return nil
}

func applyEvent(q querier, e HookEvent, projectID, itemID string, edits *editTracker) error {
	if e.Session == "" {
		return nil
	}
	tool := e.Tool
	if tool == "" {
		tool = ToolClaude
	}
	if e.TS.IsZero() {
		e.TS = time.Now()
	}
	ts := e.TS.UnixMilli()
	var cur struct {
		state, action, model, project, item, cwd string
		since, seen                              int64
	}
	err := q.QueryRow(`SELECT state, state_since, last_action, last_seen, model, project_id, item_id, cwd
		FROM agent_sessions WHERE tool = ? AND session = ?`, tool, e.Session).
		Scan(&cur.state, &cur.since, &cur.action, &cur.seen, &cur.model, &cur.project, &cur.item, &cur.cwd)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read session: %w", err)
	}
	next := transition(e)
	action := cut(e.Action, maxActionLen)
	if !exists {
		st := next
		if st == "" {
			st = StateWorking
			if e.Event == "Notification" {
				st = StateWaiting
			}
		}
		origin, err := originFor(q, e.Cwd)
		if err != nil {
			return err
		}
		if _, err := q.Exec(`INSERT INTO agent_sessions (tool, session, project_id, item_id, model, state, state_since, last_action, last_seen, origin, cwd)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			tool, e.Session, projectID, itemID, cut(e.Model, maxActionLen), st, ts, action, ts, origin, cut(e.Cwd, 300)); err != nil {
			return fmt.Errorf("insert session: %w", err)
		}
		cur.project = projectID
	} else {
		st, since := cur.state, cur.since
		if next != "" && next != cur.state {
			st, since = next, ts
		}
		if action == "" {
			action = cur.action
		}
		model := cur.model
		if e.Model != "" {
			model = cut(e.Model, maxActionLen)
		}
		if projectID != "" {
			cur.project, cur.item = projectID, itemID
		}
		cwd := cur.cwd
		if e.Cwd != "" {
			cwd = cut(e.Cwd, 300)
		}
		if _, err := q.Exec(`UPDATE agent_sessions SET project_id = ?, item_id = ?, model = ?, state = ?, state_since = ?,
			last_action = ?, last_seen = max(last_seen, ?), cwd = ? WHERE tool = ? AND session = ?`,
			cur.project, cur.item, model, st, since, action, ts, cwd, tool, e.Session); err != nil {
			return fmt.Errorf("update session: %w", err)
		}
	}
	if e.Event != "PreToolUse" {
		return nil
	}
	if op, ok := BrainOp(e.ToolName); ok {
		if err := insertBrainEvent(q, BrainEvent{TS: e.TS, Tool: tool, Session: e.Session, ProjectID: cur.project, Op: op, Target: e.Target}); err != nil {
			return err
		}
	}
	if editTools[e.ToolName] {
		return edits.first(q, tool, e.Session, cur.project)
	}
	return nil
}

// first queues an "edit" event for the first edit of a session.
func (t *editTracker) first(q querier, tool, session, projectID string) error {
	short := session
	if len(short) > 8 {
		short = short[:8]
	}
	text := tool + " session " + short
	if t.seen[text] {
		return nil
	}
	t.seen[text] = true
	var n int
	if err := q.QueryRow(`SELECT count(*) FROM events WHERE kind = 'edit' AND ts >= ? AND text = ?`,
		time.Now().Add(-7*24*time.Hour).Unix(), text).Scan(&n); err != nil {
		return fmt.Errorf("edit events: %w", err)
	}
	if n == 0 {
		t.pending = append(t.pending, pendingEvent{projectID: projectID, text: text})
	}
	return nil
}

// originOwner marks a session the owner started (rows from before it was
// configurable may hold another name; only the dispatch: prefix matters).
const originOwner = "owner"

// originFor is dispatch:<run id> when cwd is inside a dispatcher worktree.
func originFor(q querier, cwd string) (string, error) {
	if cwd == "" {
		return originOwner, nil
	}
	rows, err := q.Query(`SELECT path, run_id FROM worktrees`)
	if err != nil {
		return "", fmt.Errorf("worktrees: %w", err)
	}
	defer func() { _ = rows.Close() }()
	best, bestLen := originOwner, -1
	for rows.Next() {
		var path, run string
		if err := rows.Scan(&path, &run); err != nil {
			return "", fmt.Errorf("worktrees: %w", err)
		}
		if within(cwd, path) && len(path) > bestLen && run != "" {
			best, bestLen = "dispatch:"+run, len(path)
		}
	}
	return best, rows.Err()
}

// within reports whether path is root or below it (separator aware).
func within(path, root string) bool {
	path, root = filepath.Clean(path), filepath.Clean(root)
	return path == root || strings.HasPrefix(path, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator))
}

// Session is one agent session as shown in the UI.
type Session struct {
	Tool       string    `json:"tool"`
	Session    string    `json:"session"`
	ProjectID  string    `json:"project_id"`
	Project    string    `json:"project"`
	ItemID     string    `json:"item_id"`
	Model      string    `json:"model"`
	State      string    `json:"state"`
	LastAction string    `json:"last_action"`
	Origin     string    `json:"origin"`
	Cwd        string    `json:"cwd"`
	StateSince time.Time `json:"state_since"`
	LastSeen   time.Time `json:"last_seen"`
	USD        float64   `json:"usd"`
}

var stateRank = map[string]int{StateApproval: 0, StateWaiting: 1, StateWorking: 2, StateIdle: 3, StateEnded: 4}

// List returns sessions seen within since of now, with derived idle/ended
// states and API-equivalent USD from the price table at config.PricesPath().
func List(db *state.DB, now time.Time, since time.Duration) ([]Session, error) {
	p, err := usage.LoadPrices(config.PricesPath())
	if err != nil {
		p = usage.SeedPrices()
	}
	return ListWith(db, now, since, p)
}

// ListWith is List with an explicit price table. Order: approval, waiting,
// working, idle, ended, then most recently seen first.
func ListWith(db *state.DB, now time.Time, since time.Duration, prices usage.Prices) ([]Session, error) {
	rows, err := db.Query(`SELECT a.tool, a.session, a.project_id, coalesce(p.name, ''), a.item_id, a.model, a.state,
			a.state_since, a.last_action, a.last_seen, a.origin, a.cwd
		FROM agent_sessions a LEFT JOIN projects p ON p.id = a.project_id
		WHERE a.last_seen >= ?`, now.Add(-since).UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	var out []Session
	for rows.Next() {
		var s Session
		var stateSince, lastSeen int64
		if err := rows.Scan(&s.Tool, &s.Session, &s.ProjectID, &s.Project, &s.ItemID, &s.Model, &s.State,
			&stateSince, &s.LastAction, &lastSeen, &s.Origin, &s.Cwd); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan session: %w", err)
		}
		s.StateSince, s.LastSeen = time.UnixMilli(stateSince), time.UnixMilli(lastSeen)
		switch {
		case s.State != StateEnded && now.Sub(s.LastSeen) > EndedAfter:
			s.State, s.StateSince = StateEnded, s.LastSeen.Add(EndedAfter)
		case s.State == StateWaiting && now.Sub(s.StateSince) > IdleAfter:
			s.State, s.StateSince = StateIdle, s.StateSince.Add(IdleAfter)
		}
		out = append(out, s)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	for i := range out {
		if err := sessionCost(db, &out[i], prices); err != nil {
			return nil, err
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if stateRank[a.State] != stateRank[b.State] {
			return stateRank[a.State] < stateRank[b.State]
		}
		if !a.LastSeen.Equal(b.LastSeen) {
			return a.LastSeen.After(b.LastSeen)
		}
		return a.Session < b.Session
	})
	return out, nil
}

// sessionCost fills USD from the session's usage rows, and Model when the
// hooks did not report one (the most recently used model).
func sessionCost(db *state.DB, s *Session, prices usage.Prices) error {
	rows, err := db.Query(`SELECT model, sum(input), sum(output), sum(cache_write5m), sum(cache_write1h), sum(cache_read), max(ts)
		FROM usage WHERE tool = ? AND session = ? GROUP BY model`, s.Tool, s.Session)
	if err != nil {
		return fmt.Errorf("session usage: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var lastTS int64 = -1
	lastModel := ""
	for rows.Next() {
		var r usage.Record
		var ts int64
		if err := rows.Scan(&r.Model, &r.Input, &r.Output, &r.CacheWrite5m, &r.CacheWrite1h, &r.CacheRead, &ts); err != nil {
			return fmt.Errorf("session usage: %w", err)
		}
		if usd, ok := usage.Cost(r, prices); ok {
			s.USD += usd
		}
		if ts > lastTS {
			lastTS, lastModel = ts, r.Model
		}
	}
	if s.Model == "" {
		s.Model = lastModel
	}
	return rows.Err()
}

// ResolverFor maps a cwd to (project, item): a dispatcher worktree from the
// worktrees table first, then the deepest non-ignored registered project.
// The item comes from the worktree row, else from a baton/<ID>-... branch
// read from .git/HEAD (no git process). Must not be called inside a
// transaction on db.
func ResolverFor(db *state.DB) func(cwd string) (projectID, itemID string) {
	return func(cwd string) (string, string) {
		if cwd == "" {
			return "", ""
		}
		if p, item, ok := worktreeFor(db, cwd); ok {
			return p, item
		}
		all, err := projects.List(db, projects.Filter{})
		if err != nil {
			return "", ""
		}
		live := all[:0]
		for _, p := range all {
			if p.Track != projects.TrackIgnored {
				live = append(live, p)
			}
		}
		p, ok := projects.ForPathIn(live, cwd)
		if !ok {
			return "", ""
		}
		return p.ID, branchItem(headBranch(cwd))
	}
}

func worktreeFor(db *state.DB, cwd string) (string, string, bool) {
	rows, err := db.Query(`SELECT path, project_id, item_id FROM worktrees`)
	if err != nil {
		return "", "", false
	}
	defer func() { _ = rows.Close() }()
	type wt struct{ path, project, item string }
	var all []wt
	for rows.Next() {
		var w wt
		if rows.Scan(&w.path, &w.project, &w.item) == nil {
			all = append(all, w)
		}
	}
	for _, c := range []string{cwd, evalExisting(cwd)} {
		best, bestLen := wt{}, -1
		for _, w := range all {
			if within(c, w.path) && len(w.path) > bestLen {
				best, bestLen = w, len(w.path)
			}
		}
		if bestLen >= 0 {
			return best.project, best.item, true
		}
	}
	return "", "", false
}

func evalExisting(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// headBranch returns the checked-out branch of the repo containing dir,
// reading .git/HEAD (or the gitdir a .git file points to).
func headBranch(dir string) string {
	for d := filepath.Clean(dir); ; {
		gitPath := filepath.Join(d, ".git")
		if fi, err := os.Stat(gitPath); err == nil {
			gitDir := gitPath
			if !fi.IsDir() {
				b, err := os.ReadFile(gitPath)
				if err != nil {
					return ""
				}
				gd, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
				if !ok {
					return ""
				}
				gitDir = strings.TrimSpace(gd)
				if !filepath.IsAbs(gitDir) {
					gitDir = filepath.Join(d, gitDir)
				}
			}
			b, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
			if err != nil {
				return ""
			}
			ref, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "ref: refs/heads/")
			if !ok {
				return ""
			}
			return ref
		}
		parent := filepath.Dir(d)
		if parent == d {
			return ""
		}
		d = parent
	}
}

var branchItemRe = regexp.MustCompile(`^baton/([DT]-\d+)(?:-|$)`)

// branchItem returns the item ID of a baton/<ID>-<slug> branch, else "".
func branchItem(branch string) string {
	if m := branchItemRe.FindStringSubmatch(branch); m != nil {
		return m[1]
	}
	return ""
}
