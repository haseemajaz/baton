// Package metrics answers "how well do agents do": the outcome, time and cost of the task runs of the
// last days per project and per engine, and the hosts agents were refused. It only reads what Baton
// already stores (runs, events) and what satellites reported; it never writes.
//
// What is counted:
//
//   - A task run is one attempt at a backlog item: the run that started it plus the runs that continue
//     it without a new decision of the owner. A retry after a transient failure or a cost cap and a fix
//     run after a failed gate carry runs.retry_of. A run Baton put back to Ready (an infrastructure
//     failure, a restart) or that was sent back only to bring its branch up to date has no such link, but
//     a cause (runs.cause); it is joined to the next run of the same item. The last run gives the attempt
//     its outcome and its engine; the cost and the working time are the sums of all of its runs.
//   - A run started after the owner sent the work back, stopped it, or pressed Retry on a blocked item is
//     a new task run.
//   - Decided: merged, sent back, discarded or failed. Not decided: in review, open (running or waiting
//     to be started again), stopped by the owner, and work that was already on the base branch. Success
//     rate = merged / decided, and is left out under MinDecided.
//   - A merge reverted through Baton is stored as discarded only when that run is still the item's latest
//     one; every other revert (by hand, or after the item ran again) still counts as merged.
//   - Routine, review and investigation runs (R- items) are not task runs; only their number and cost are
//     reported.
//   - A task run belongs to the day it first started in, in the budget's time zone.
package metrics

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"baton/internal/dispatch"
	"baton/internal/spending"
	"baton/internal/state"
)

const (
	// MinDecided is how many decided task runs a success rate needs; under it a percentage misleads.
	MinDecided = 5
	// lookbackDays is how far before the window runs are read, so that a retry inside it finds the run
	// it belongs to (which then keeps it out of the window). A rebase may come long after the run.
	lookbackDays = 30
	// maxRuns bounds one read of the runs table.
	maxRuns = 20000
)

// Windows are the windows the metrics are offered for, in days.
var Windows = []int{7, 30, 90}

// Run is one agent run. Device is "" for this machine; run and project ids are unique per device.
type Run struct {
	Device, ID, RetryOf     string
	ProjectID, ItemID       string
	Tool, Profile, Model    string
	State, Reason, Cause    string
	Started, Ended          time.Time // Ended is zero while it runs
	USD                     float64
	ProjectKey, ProjectName string // what the project is grouped by and shown as ("" = ProjectID)
}

// Window is a range of whole calendar days in Loc, today included.
type Window struct {
	Days     int
	From, To time.Time
	Loc      *time.Location
}

// NewWindow is the last days calendar days up to now.
func NewWindow(now time.Time, days int, loc *time.Location) Window {
	return Window{Days: days, From: spending.StartOfDay(now, loc).AddDate(0, 0, 1-days), To: now, Loc: loc}
}

// ReadFrom is the time runs must be read from to compute the window.
func (w Window) ReadFrom() time.Time { return w.From.AddDate(0, 0, -lookbackDays) }

// Group is the result of a set of task runs. A nil number has nothing to be computed from.
type Group struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	Runs int    `json:"runs"`
	// Open: running, or put back by Baton and waiting to start again.
	Open     int `json:"open"`
	InReview int `json:"in_review"`

	Merged    int `json:"merged"`
	SentBack  int `json:"sent_back"`
	Discarded int `json:"discarded"`
	Failed    int `json:"failed"`
	Decided   int `json:"decided"`
	// Stopped by the owner, and AlreadyDone (the work was on the base branch): neither is decided.
	Stopped     int `json:"stopped"`
	AlreadyDone int `json:"already_done"`

	// SuccessRate is Merged / Decided; nil under MinDecided.
	SuccessRate *float64 `json:"success_rate"`
	// MedianSec and AvgUSD are over the task runs that are neither open nor stopped.
	MedianSec *int64   `json:"median_sec"`
	AvgUSD    *float64 `json:"avg_usd"`
	USD       float64  `json:"usd"`
	// USDPerMerged is everything spent here divided by what was merged.
	USDPerMerged *float64 `json:"usd_per_merged"`

	secs      []int64
	closedUSD float64
}

// Week is one calendar week (Monday first); the first and the last of a window are usually partial.
type Week struct {
	Start  string  `json:"start"` // YYYY-MM-DD
	Runs   int     `json:"runs"`
	Merged int     `json:"merged"`
	USD    float64 `json:"usd"`
}

// Other is the routine, review and investigation runs.
type Other struct {
	Runs int     `json:"runs"`
	USD  float64 `json:"usd"`
}

// Report is the metrics of one window.
type Report struct {
	Totals   Group   `json:"totals"`
	Projects []Group `json:"projects"`
	Engines  []Group `json:"engines"`
	Weeks    []Week  `json:"weeks"`
	Other    Other   `json:"other"`
}

// LoadRuns reads this machine's runs for w, oldest first. truncated: there were more than maxRuns and the
// oldest are missing.
func LoadRuns(ctx context.Context, db *state.DB, w Window) (runs []Run, truncated bool, err error) {
	rows, err := db.QueryContext(ctx, `SELECT id, retry_of, project_id, item_id, tool, profile, model, state, reason, cause, started, ended, usd
		FROM runs WHERE started >= ? AND started <= ? ORDER BY started DESC, rowid DESC LIMIT ?`, w.ReadFrom().Unix(), w.To.Unix(), maxRuns+1)
	if err != nil {
		return nil, false, fmt.Errorf("metrics: runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var r Run
		var started, ended int64
		if err := rows.Scan(&r.ID, &r.RetryOf, &r.ProjectID, &r.ItemID, &r.Tool, &r.Profile, &r.Model, &r.State, &r.Reason, &r.Cause,
			&started, &ended, &r.USD); err != nil {
			return nil, false, fmt.Errorf("metrics: runs: %w", err)
		}
		r.Started = time.Unix(started, 0)
		if ended > 0 {
			r.Ended = time.Unix(ended, 0)
		}
		runs = append(runs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("metrics: runs: %w", err)
	}
	if len(runs) > maxRuns {
		runs, truncated = runs[:maxRuns], true
	}
	slices.Reverse(runs)
	return runs, truncated, nil
}

// attempt is one task run: its runs, oldest first.
type attempt []Run

func (a attempt) last() Run { return a[len(a)-1] }

// cause is r's cause; a satellite from before the field tells a requeue by the end of the reason only.
func cause(r Run) string {
	if r.Cause == "" && r.State == dispatch.StateFailed && strings.HasSuffix(r.Reason, dispatch.RequeuedNote) {
		return dispatch.CauseRequeued
	}
	return r.Cause
}

// continues reports whether the item's next run goes on with r.
func continues(r Run) bool {
	switch cause(r) {
	case dispatch.CauseRequeued:
		return r.State == dispatch.StateFailed
	case dispatch.CauseRebase:
		return r.State == dispatch.StateSentBack
	}
	return false
}

// attempts joins runs into task runs, see the package comment.
func attempts(runs []Run) []attempt {
	runs = slices.Clone(runs)
	sort.SliceStable(runs, func(i, j int) bool {
		a, b := runs[i], runs[j]
		if !a.Started.Equal(b.Started) {
			return a.Started.Before(b.Started)
		}
		return a.RetryOf == "" && b.RetryOf != "" // a retry may start in the second its run did
	})
	var out []attempt
	byRun, byItem := map[string]int{}, map[string]int{}
	for _, r := range runs {
		run, item := r.Device+"\x00"+r.ID, r.Device+"\x00"+r.ProjectID+"\x00"+r.ItemID
		i, ok := byRun[r.Device+"\x00"+r.RetryOf]
		if r.RetryOf == "" || !ok {
			i, ok = byItem[item]
			ok = ok && continues(out[i].last())
		}
		if ok {
			out[i] = append(out[i], r)
		} else {
			i = len(out)
			out = append(out, attempt{r})
		}
		byRun[run], byItem[item] = i, i
	}
	return out
}

func (g *Group) add(a attempt) {
	g.Runs++
	usd, sec, ended := 0.0, int64(0), true
	for _, r := range a {
		usd += r.USD
		if r.Ended.IsZero() {
			ended = false
		} else {
			sec += max(0, int64(r.Ended.Sub(r.Started)/time.Second))
		}
	}
	g.USD += usd
	switch last := a.last(); {
	case continues(last):
		g.Open++
		return
	case last.State == dispatch.StateFailed && cause(last) == dispatch.CauseStopped:
		g.Stopped++
		return
	case last.State == dispatch.StateFailed && cause(last) == dispatch.CauseAlreadyDone:
		g.AlreadyDone++
	case last.State == dispatch.StateMerged:
		g.Merged++
	case last.State == dispatch.StateSentBack:
		g.SentBack++
	case last.State == dispatch.StateDiscarded:
		g.Discarded++
	case last.State == dispatch.StateReview:
		g.InReview++
	case last.State == dispatch.StateFailed:
		g.Failed++
	default:
		g.Open++
		return
	}
	g.closedUSD += usd
	if ended {
		g.secs = append(g.secs, sec)
	}
}

func (g *Group) finish() {
	g.Decided = g.Merged + g.SentBack + g.Discarded + g.Failed
	if g.Decided >= MinDecided {
		v := float64(g.Merged) / float64(g.Decided)
		g.SuccessRate = &v
	}
	if n := g.Runs - g.Open - g.Stopped; n > 0 {
		v := g.closedUSD / float64(n)
		g.AvgUSD = &v
	}
	if g.Merged > 0 {
		v := g.USD / float64(g.Merged)
		g.USDPerMerged = &v
	}
	if n := len(g.secs); n > 0 {
		slices.Sort(g.secs)
		v := (g.secs[(n-1)/2] + g.secs[n/2]) / 2
		g.MedianSec = &v
	}
}

// groups collects task runs under keys.
type groups map[string]*Group

func (gs groups) add(key, name string, a attempt) {
	g := gs[key]
	if g == nil {
		g = &Group{Key: key, Name: name}
		gs[key] = g
	}
	g.add(a)
}

// list returns the finished groups, most task runs first.
func (gs groups) list() []Group {
	out := make([]Group, 0, len(gs))
	for _, g := range gs {
		g.finish()
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Runs != out[j].Runs {
			return out[i].Runs > out[j].Runs
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// engine names what ran: the engine, its provider profile and the model.
func engine(r Run) string {
	s := r.Tool
	if r.Profile != "" {
		s += " (" + r.Profile + ")"
	}
	if r.Model != "" {
		s += " · " + r.Model
	}
	return s
}

func monday(t time.Time, loc *time.Location) time.Time {
	d := spending.StartOfDay(t, loc)
	return d.AddDate(0, 0, -(int(d.Weekday())+6)%7)
}

// Compute reports runs (read from w.ReadFrom on, in any order) for w.
func Compute(runs []Run, w Window) Report {
	inWindow := func(t time.Time) bool { return !t.Before(w.From) && !t.After(w.To) }
	var rep Report
	var tasks []Run
	for _, r := range runs {
		if !dispatch.IsRoutineItem(r.ItemID) {
			tasks = append(tasks, r)
		} else if inWindow(r.Started) {
			rep.Other.Runs++
			rep.Other.USD += r.USD
		}
	}
	byWeek := map[string]int{}
	for d := monday(w.From, w.Loc); !d.After(w.To); d = d.AddDate(0, 0, 7) {
		key := spending.DayOf(d, w.Loc)
		byWeek[key] = len(rep.Weeks)
		rep.Weeks = append(rep.Weeks, Week{Start: key})
	}
	byProject, byEngine := groups{}, groups{}
	for _, a := range attempts(tasks) {
		first, last := a[0], a.last()
		if !inWindow(first.Started) {
			continue
		}
		key, name := first.ProjectKey, first.ProjectName
		if key == "" {
			key = first.ProjectID
		}
		if name == "" {
			name = first.ProjectID
		}
		rep.Totals.add(a)
		byProject.add(key, name, a)
		byEngine.add(engine(last), engine(last), a)
		wk := &rep.Weeks[byWeek[spending.DayOf(monday(first.Started, w.Loc), w.Loc)]]
		wk.Runs++
		if last.State == dispatch.StateMerged {
			wk.Merged++
		}
		for _, r := range a {
			wk.USD += r.USD
		}
	}
	rep.Totals.finish()
	rep.Projects, rep.Engines = byProject.list(), byEngine.list()
	return rep
}
