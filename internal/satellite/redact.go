package satellite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/engines"
	"baton/internal/projects"
	"baton/internal/state"
	"baton/internal/usage"
)

// Payloads of the project-scoped batch kinds. Redact re-encodes them through
// these types, so a field that is not listed here never leaves the Mac.
// Usage, session and brain_event rows pass as they are unless their project
// sends totals only.

// ProjectPayload describes a mac-homed project (kind project).
type ProjectPayload struct {
	ProjectID string `json:"project_id"`
	Name      string `json:"name"`
	Profile   string `json:"profile"`
	Home      string `json:"home"`
	Upload    bool   `json:"upload"`
	// Work: the sending machine's own policy calls the project a work project. A receiver that does not
	// know the profile name (a different config) still hides it.
	Work bool `json:"work,omitempty"`
}

// NotePayload is one item note.
type NotePayload struct {
	Key  string `json:"key"`
	Text string `json:"text"`
}

// ItemPayload is a backlog item (kind item). Body lines never go up.
type ItemPayload struct {
	ProjectID string        `json:"project_id"`
	ID        string        `json:"id"`
	Title     string        `json:"title"`
	Status    string        `json:"status"`
	Owner     string        `json:"owner,omitempty"`
	Size      string        `json:"size,omitempty"`
	Priority  int           `json:"priority,omitempty"`
	Tags      []string      `json:"tags,omitempty"`
	Notes     []NotePayload `json:"notes,omitempty"`
}

// FileStat is a changed file's name and line counts (never its diff).
type FileStat struct {
	Path    string `json:"path"`
	Added   int    `json:"added"`
	Deleted int    `json:"deleted"`
}

// RunPayload is an agent run's state and summary metadata (kind run):
// never its diff, worktree, session or gate output. Gates is "passed",
// "failed" or "" (the gates did not run).
type RunPayload struct {
	ProjectID string     `json:"project_id"`
	Project   string     `json:"project,omitempty"`
	ItemID    string     `json:"item_id"`
	RunID     string     `json:"run_id"`
	Tool      string     `json:"tool"`
	Model     string     `json:"model"`
	Size      string     `json:"size,omitempty"`
	Branch    string     `json:"branch,omitempty"`
	Gates     string     `json:"gates,omitempty"`
	State     string     `json:"state"`
	Reason    string     `json:"reason,omitempty"`
	Summary   string     `json:"summary,omitempty"`
	Started   int64      `json:"started"`
	Ended     int64      `json:"ended,omitempty"`
	USD       float64    `json:"usd"`
	Files     []FileStat `json:"files,omitempty"`
	// RetryOf is the failed run this automatic retry repeats ("" = none).
	RetryOf string `json:"retry_of,omitempty"`
	// Cause is dispatch.Run.Cause, a fixed word that survives a withheld reason ("" = none, or a
	// satellite from before it).
	Cause string `json:"cause,omitempty"`
	// Provider is the provider profile of a Claude run: one of engines.Profiles, never other text.
	Provider string `json:"provider,omitempty"`
}

// GateCheck is one check's outcome, without its output.
type GateCheck struct {
	Check  string `json:"check"`
	Status string `json:"status"`
}

// GatePayload is a gate run's result (kind gate).
type GatePayload struct {
	ProjectID string      `json:"project_id"`
	At        int64       `json:"at"`
	Mode      string      `json:"mode"`
	Passed    bool        `json:"passed"`
	Checks    []GateCheck `json:"checks"`
}

// TotalsPayload is a project's day totals (kind totals): all a work
// project with uploads off ever sends. USD is the day's session cost, Runs
// and RunUSD its agent runs (started that day) and their cost; Counts are
// the item counts by status (empty for a past day sent by a backfill).
type TotalsPayload struct {
	ProjectID string         `json:"project_id"`
	Project   string         `json:"project"`
	Day       string         `json:"day"`
	USD       float64        `json:"usd"`
	Counts    map[string]int `json:"counts"`
	Runs      int            `json:"runs,omitempty"`
	RunUSD    float64        `json:"run_usd,omitempty"`
}

// Scope is what Redact needs to know about an item's project.
type Scope struct {
	Work      bool
	Upload    bool
	Pseudonym string // <work profile>-<n>, stable per project
}

// Redact returns what of one outbox item may leave the Mac; ok=false drops
// it. A work project with uploads off yields only totals, under its
// pseudonym. Otherwise items keep ID, title, status, owner, size, priority,
// tags, decision options and recommendation, plus Context and Evidence
// notes without paths or code fences; run summaries and reasons follow the
// same rule; gate results lose their output. A run's changed file names and
// line counts go only for a private project or a work project with
// uploads on (the owner, 2026-12-19); never code or diffs.
func Redact(kind string, payload json.RawMessage, sc Scope) (json.RawMessage, bool) {
	if !batchKinds[kind] {
		return nil, false
	}
	if sc.Work && !sc.Upload {
		if kind != KindTotals {
			return nil, false
		}
		var t TotalsPayload
		if json.Unmarshal(payload, &t) != nil || sc.Pseudonym == "" {
			return nil, false
		}
		t.ProjectID, t.Project = sc.Pseudonym, sc.Pseudonym
		return encode(t)
	}
	switch kind {
	case KindItem:
		var it ItemPayload
		if json.Unmarshal(payload, &it) != nil {
			return nil, false
		}
		var notes []NotePayload
		for _, n := range it.Notes {
			switch n.Key {
			case backlog.KeyOptions, backlog.KeyRecommendation:
				notes = append(notes, n)
			case backlog.KeyContext, backlog.KeyEvidence:
				if safeText(n.Text) {
					notes = append(notes, n)
				}
			}
		}
		it.Notes = notes
		return encode(it)
	case KindRun:
		var r RunPayload
		if json.Unmarshal(payload, &r) != nil {
			return nil, false
		}
		if !safeText(r.Summary) {
			r.Summary = ""
		}
		if !safeText(r.Reason) {
			r.Reason = "(withheld: mentions paths or code)"
		}
		r.Cause = dispatch.KnownCause(r.Cause)
		if _, ok := engines.GetProfile(r.Provider); !ok {
			r.Provider = ""
		}
		if !filesAllowed(sc) {
			r.Files = nil
		}
		return encode(r)
	case KindGate:
		var g GatePayload
		if json.Unmarshal(payload, &g) != nil {
			return nil, false
		}
		return encode(g)
	case KindProject:
		var p ProjectPayload
		if json.Unmarshal(payload, &p) != nil {
			return nil, false
		}
		return encode(p)
	case KindTotals:
		var t TotalsPayload
		if json.Unmarshal(payload, &t) != nil {
			return nil, false
		}
		return encode(t)
	}
	if !json.Valid(payload) {
		return nil, false
	}
	return payload, true
}

// filesAllowed reports whether a run's file names may leave the Mac: for a
// private project, or a work project with uploads on. (A work project
// with uploads off sends totals only; this is the explicit rule behind
// that, so a change to the early return cannot let paths through.)
func filesAllowed(sc Scope) bool {
	return !sc.Work || sc.Upload
}

// safeText reports whether a note may leave the Mac: no path separators and
// no code fences (such notes can quote code).
func safeText(s string) bool {
	return !strings.ContainsAny(s, `/\`) && !strings.Contains(s, "```")
}

func encode(v any) (json.RawMessage, bool) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	return b, true
}

// payloadProject reads the project_id field of a payload ("" when absent).
func payloadProject(payload json.RawMessage) string {
	var p struct {
		ProjectID string `json:"project_id"`
	}
	_ = json.Unmarshal(payload, &p) // a payload without the field has no project
	return p.ProjectID
}

// isPseudonym reports whether s is a pseudonym of the work profile work:
// work-<n>. Server and satellite must use the same work_profile_name.
func isPseudonym(work, s string) bool {
	n, ok := strings.CutPrefix(s, work+"-")
	if work == "" || !ok || n == "" {
		return false
	}
	for _, r := range n {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// pseudonymDevice marks project_keys rows on the Mac that hold pseudonyms.
const pseudonymDevice = "pseudonym"

// Pseudonym returns the stable <work>-<n> name of a project, assigning the
// next number on first use. It lives in the Mac's project_keys table.
func Pseudonym(db *state.DB, work, projectID string) (string, error) {
	if work == "" {
		return "", errNoWorkProfile
	}
	tx, err := db.Begin()
	if err != nil {
		return "", fmt.Errorf("pseudonym: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var key string
	err = tx.QueryRow(`SELECT key FROM project_keys WHERE device = ? AND local_id = ?`, pseudonymDevice, projectID).Scan(&key)
	if err == nil {
		return key, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("pseudonym: %w", err)
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM project_keys WHERE device = ?`, pseudonymDevice).Scan(&n); err != nil {
		return "", fmt.Errorf("pseudonym: %w", err)
	}
	key = fmt.Sprintf("%s-%d", work, n+1)
	if _, err := tx.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, ?, ?)`,
		key, pseudonymDevice, projectID, projectID); err != nil {
		return "", fmt.Errorf("pseudonym: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("pseudonym: %w", err)
	}
	return key, nil
}

// BuildTotals returns today's totals of each tracked work project: its
// API-equivalent cost since midnight, its runs started today and their
// cost, and its item counts by status.
func BuildTotals(db *state.DB, cfg config.Config, now time.Time, prices usage.Prices) ([]TotalsPayload, error) {
	tracked := projects.TrackTracked
	list, err := projects.List(db, projects.Filter{Track: &tracked})
	if err != nil {
		return nil, err
	}
	y, m, d := now.Date()
	midnight := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	rows, err := usage.SummarizeWith(db, midnight, "project", prices)
	if err != nil {
		return nil, err
	}
	cost := map[string]float64{}
	for _, r := range rows {
		cost[r.Key] = r.USD
	}
	var out []TotalsPayload
	for _, p := range list {
		if !cfg.IsWork(p.Profile) {
			continue
		}
		t := TotalsPayload{ProjectID: p.ID, Project: p.Name, Day: day(now), USD: cost[p.ID], Counts: map[string]int{}}
		runs, err := runsByDay(db, p.ID, midnight)
		if err != nil {
			return nil, err
		}
		t.Runs, t.RunUSD = runs[t.Day].n, runs[t.Day].usd
		// An unreadable BACKLOG.md leaves the counts empty; the cost still goes up.
		if doc, err := backlog.OpenStore(p.Path).Load(); err == nil {
			for _, it := range doc.Items() {
				t.Counts[it.Status.Title()]++
			}
		}
		out = append(out, t)
	}
	return out, nil
}
