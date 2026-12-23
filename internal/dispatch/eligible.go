package dispatch

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/breaker"
	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/spending"
	"baton/internal/state"
)

// Tools a run can use.
const (
	ToolClaude = "claude"
	ToolCodex  = "codex"
)

// Candidate is an item the dispatcher could start.
type Candidate struct {
	ProjectID, Project, ItemID, Title, Size, Model, Tool string
	Priority                                             int
	// Profile and Route are set by routing (see Dispatcher.Router).
	Profile, Route string

	proj projects.Project
	item backlog.Item
	// cap overrides the size's USD cap when > 0 (a routine's own cap).
	cap float64
	// retryOf is the failed run an automatic retry repeats ("" = none);
	// previous describes that attempt for the prompt.
	retryOf, previous string
}

// opusTags route an item to the large model whatever its size: work where a
// mistake is expensive or the task is design rather than code.
var opusTags = []string{"security", "data", "prod", "arch", "design"}

// candidate fills tool, model and size for an item (missing size = m).
// s and m run on models.dispatch_small (Sonnet), l and any item tagged with
// an opusTag on models.dispatch_large (Opus).
func candidate(cfg config.Config, p projects.Project, it backlog.Item) Candidate {
	size := it.Size
	if size == "" {
		size = "m"
	}
	tool, model := ToolClaude, cfg.Models.DispatchSmall
	if size == "l" || slices.ContainsFunc(it.Tags, func(t string) bool { return slices.Contains(opusTags, t) }) {
		model = cfg.Models.DispatchLarge
	}
	if slices.Contains(it.Tags, "codex") {
		tool, model = ToolCodex, "" // Codex uses its own configured default model
	}
	return Candidate{ProjectID: p.ID, Project: p.Name, ItemID: it.ID, Title: it.Title, Size: size,
		Model: model, Tool: tool, Priority: it.Priority, proj: p, item: it}
}

// dueWindow is how long after its start time a scheduled task goes ahead of the queue.
const dueWindow = 24 * time.Hour

// compareCandidates orders the queue: tasks whose start time (T-79) has just come, then priority
// p1..p3, then none, then the oldest item number.
func compareCandidates(loc *time.Location, now time.Time) func(a, b Candidate) int {
	rank := func(c Candidate) (int, int) {
		due := 1
		if t, ok := c.item.StartTime(loc); ok && !t.After(now) && now.Sub(t) < dueWindow {
			due = 0
		}
		if c.Priority == 0 {
			return due, 4
		}
		return due, c.Priority
	}
	return func(a, b Candidate) int {
		da, pa := rank(a)
		db, pb := rank(b)
		return cmp.Or(cmp.Compare(da, db), cmp.Compare(pa, pb), cmp.Compare(a.item.Num, b.item.Num), cmp.Compare(a.Project, b.Project))
	}
}

// Eligible lists the items the dispatcher may start on its own, best first
// (compareCandidates): Ready items
// owned by @agent in tracked git projects, not tagged #prod or #security, not
// decisions, not waiting for a task that is not Done (backlog.Dependencies), without a running run, in projects with fewer than
// MaxUnreviewed runs waiting for review (item still In review) and no
// merge/rebase in progress in the main tree. Budget, concurrency and the Codex cap are applied by Tick.
func Eligible(db *state.DB, cfg config.Config, now time.Time) ([]Candidate, error) {
	waiting, err := breaker.Waiting(db, now)
	if err != nil {
		return nil, err // fail closed: items put back after an infrastructure failure must keep waiting
	}
	t := projects.TrackTracked
	ps, err := projects.List(db, projects.Filter{Track: &t})
	if err != nil {
		return nil, err
	}
	running, err := activeItems(db)
	if err != nil {
		return nil, err
	}
	unreviewed, err := unreviewedByProject(db, ps)
	if err != nil {
		return nil, err
	}
	loc := spending.Location(db, cfg)
	var git []projects.Project
	for _, p := range ps {
		if !p.Git || unreviewed[p.ID] >= cfg.Dispatch.MaxUnreviewed || operationInProgress(p.Path) != "" {
			continue
		}
		git = append(git, p)
	}
	refs, _ := actions.List(git, backlog.Ready) // an unreadable backlog only hides that project
	var out []Candidate
	for _, r := range refs {
		it := r.Item
		if it.Kind != backlog.KindTask || it.Owner != "agent" || running[r.Project.ID+"/"+it.ID] ||
			slices.Contains(it.Tags, "prod") || slices.Contains(it.Tags, "security") || slices.Contains(it.Tags, backlog.TagHeld) || slices.ContainsFunc(it.Tags, backlog.IsNeedsTag) || len(r.Waiting) > 0 ||
			it.StartsLater(now, loc) || !waiting[r.Project.ID+"/"+it.ID].IsZero() {
			continue // (an item waiting for another task, or waiting for a person (any needs-* tag), or held until Run is pressed, or scheduled for later, or waiting out a delayed retry after an infrastructure failure, is not started on its own)
		}
		out = append(out, candidate(cfg, r.Project, it))
	}
	slices.SortStableFunc(out, compareCandidates(loc, now))
	return out, nil
}

// activeItems returns "<project>/<item>" of runs in state running.
func activeItems(db *state.DB) (map[string]bool, error) {
	rows, err := db.Query(`SELECT project_id, item_id FROM runs WHERE state = 'running'`)
	if err != nil {
		return nil, fmt.Errorf("active runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	m := map[string]bool{}
	for rows.Next() {
		var p, i string
		if err := rows.Scan(&p, &i); err != nil {
			return nil, err
		}
		m[p+"/"+i] = true
	}
	return m, rows.Err()
}

// unreviewedByProject counts, per project of ps, the runs in review whose
// item is still In review (an item moved by hand no longer holds the project).
// A project whose backlog cannot be read keeps its full count.
func unreviewedByProject(db *state.DB, ps []projects.Project) (map[string]int, error) {
	runs, err := listRuns(db, `WHERE state = ?`, StateReview)
	if err != nil {
		return nil, err
	}
	byProject := map[string][]Run{}
	for _, r := range runs {
		byProject[r.ProjectID] = append(byProject[r.ProjectID], r)
	}
	m := map[string]int{}
	for _, p := range ps {
		rs := byProject[p.ID]
		if len(rs) == 0 {
			continue
		}
		doc, err := backlog.OpenStore(p.Path).Load()
		if err != nil {
			m[p.ID] = len(rs)
			continue
		}
		for _, r := range rs {
			if it := doc.Find(r.ItemID); it != nil && it.Status == backlog.InReview {
				m[p.ID]++
			}
		}
	}
	return m, nil
}

// ReasonMovedByHand ends a review run whose item the owner moved on the board.
const ReasonMovedByHand = "moved by hand"

// reconcileReview ends review runs whose item left In review by hand: Done
// -> merged, Ready, Blocked or a removed item -> discarded, both with
// ReasonMovedByHand. Other statuses (In progress) are left alone.
func reconcileReview(db *state.DB, now time.Time) error {
	runs, err := listRuns(db, `WHERE state = ?`, StateReview)
	if err != nil {
		return err
	}
	docs := map[string]*backlog.Document{}
	for _, r := range runs {
		doc, seen := docs[r.ProjectID]
		if !seen {
			if p, err := projects.Get(db, r.ProjectID); err == nil {
				if d, err := backlog.OpenStore(p.Path).Load(); err == nil {
					doc = d
				}
			}
			docs[r.ProjectID] = doc
		}
		if doc == nil {
			continue // unreadable backlog or project gone: decide nothing
		}
		st := StateDiscarded
		reason := ReasonMovedByHand
		switch it := doc.Find(r.ItemID); {
		case it == nil:
			reason += " (item removed)"
		case it.Status == backlog.InReview || it.Status == backlog.InProgress:
			continue
		case it.Status == backlog.Done:
			st = StateMerged
			reason += " to Done"
		default:
			reason += " to " + it.Status.Title()
		}
		if _, err := db.Exec(`UPDATE runs SET state = ?, reason = ?, state_at = ?, ended = CASE WHEN ended = 0 THEN ? ELSE ended END WHERE id = ? AND state = ?`,
			st, reason, now.Unix(), now.Unix(), r.ID, StateReview); err != nil {
			return fmt.Errorf("reconcile run %s: %w", r.ID, err)
		}
	}
	return nil
}

// heldProjects names the tracked projects not dispatched because
// MaxUnreviewed runs wait for review, as "<name> (<n> unreviewed)".
func heldProjects(db *state.DB, cfg config.Config) ([]string, error) {
	t := projects.TrackTracked
	ps, err := projects.List(db, projects.Filter{Track: &t})
	if err != nil {
		return nil, err
	}
	counts, err := unreviewedByProject(db, ps)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range ps {
		if n := counts[p.ID]; p.Git && n >= cfg.Dispatch.MaxUnreviewed {
			out = append(out, fmt.Sprintf("%s (%d unreviewed)", p.Name, n))
		}
	}
	return out, nil
}

// startOfDay is midnight of now's day in now's own zone: callers pass a time already in the budget
// zone (spending.Location), so the day starts there on every host.
func startOfDay(now time.Time) time.Time {
	y, m, d := now.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, now.Location())
}

// SpentTodayErr returns the USD of runs started since midnight of now's day (in now's zone) and the
// number of Codex runs started since then. A query that fails is an error: the budget check fails
// closed on it instead of reading a busy database as $0 spent.
func SpentTodayErr(db *state.DB, now time.Time) (usd float64, codexRuns int, err error) {
	since := startOfDay(now).Unix()
	if err := db.QueryRow(`SELECT COALESCE(SUM(usd), 0), COALESCE(SUM(tool = 'codex'), 0) FROM runs WHERE started >= ?`, since).Scan(&usd, &codexRuns); err != nil {
		return 0, 0, fmt.Errorf("spent today: %w", err)
	}
	return usd, codexRuns, nil
}

// SpentToday is SpentTodayErr for displays: a failed query reads as zero. The budget check uses SpentTodayErr.
func SpentToday(db *state.DB, now time.Time) (usd float64, codexRuns int) {
	usd, codexRuns, _ = SpentTodayErr(db, now)
	return usd, codexRuns
}

// SpentTodayProject is the USD of one project's runs started since midnight of now's day, and the caps
// of its running runs (what they may still spend).
func SpentTodayProject(db *state.DB, now time.Time, projectID string) (spent, reserved float64, err error) {
	since := startOfDay(now).Unix()
	if err := db.QueryRow(`SELECT COALESCE(SUM(usd), 0), COALESCE(SUM(CASE WHEN state = 'running' THEN cap_usd ELSE 0 END), 0)
		FROM runs WHERE project_id = ? AND started >= ?`, projectID, since).Scan(&spent, &reserved); err != nil {
		return 0, 0, fmt.Errorf("spent today by project: %w", err)
	}
	return spent, reserved, nil
}

// ReservedUSDErr is the sum of the caps of the running runs: money they may still spend (the
// satellite reports it to the pool too).
func ReservedUSDErr(db *state.DB) (float64, error) {
	var v float64
	if err := db.QueryRow(`SELECT COALESCE(SUM(cap_usd), 0) FROM runs WHERE state = 'running'`).Scan(&v); err != nil {
		return 0, fmt.Errorf("reserved: %w", err)
	}
	return v, nil
}

// ReservedUSD is ReservedUSDErr for displays.
func ReservedUSD(db *state.DB) float64 {
	v, _ := ReservedUSDErr(db)
	return v
}

// SpentMonthErr returns the USD of runs started since the start of now's month in loc
// (spending.Location: the same zone on the VM and the Mac).
func SpentMonthErr(db *state.DB, now time.Time, loc *time.Location) (float64, error) {
	var usd float64
	if err := db.QueryRow(`SELECT COALESCE(SUM(usd), 0) FROM runs WHERE started >= ?`, spending.StartOfMonth(now, loc).Unix()).Scan(&usd); err != nil {
		return 0, fmt.Errorf("spent this month: %w", err)
	}
	return usd, nil
}

// SpentMonth is SpentMonthErr for displays.
func SpentMonth(db *state.DB, now time.Time, loc *time.Location) float64 {
	usd, _ := SpentMonthErr(db, now, loc)
	return usd
}

// Limits returns the spending limits in force (spending.Effective).
func Limits(db *state.DB, cfg config.Config) spending.Limits {
	l, _ := spending.Effective(db, cfg)
	return l
}
