package metrics

import (
	"context"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/dispatch"
	"baton/internal/egress"
	"baton/internal/state"
)

func openDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func zone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

var now = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC) // a Wednesday

// run is a ten-minute run of $1 that started h hours ago.
func run(id, item, st string, h int) Run {
	r := Run{ID: id, ProjectID: "p1", ItemID: item, Tool: "claude", Model: "sonnet", State: st, Started: now.Add(-time.Duration(h) * time.Hour), USD: 1}
	if st != dispatch.StateRunning {
		r.Ended = r.Started.Add(10 * time.Minute)
	}
	return r
}

func with(r Run, f func(*Run)) Run { f(&r); return r }

func retryOf(id string) func(*Run)  { return func(r *Run) { r.RetryOf = id } }
func reason(s string) func(*Run)    { return func(r *Run) { r.Reason = s } }
func because(c string) func(*Run)   { return func(r *Run) { r.Cause = c } }
func onDevice(d string) func(*Run)  { return func(r *Run) { r.Device = d } }
func inProject(p string) func(*Run) { return func(r *Run) { r.ProjectID = p } }

func TestOutcomes(t *testing.T) {
	oldInfra := reason("API error" + dispatch.RequeuedNote) // a satellite from before the cause
	infra := because(dispatch.CauseRequeued)
	stopped := because(dispatch.CauseStopped)
	rebase := because(dispatch.CauseRebase)
	type counts struct{ runs, open, review, merged, sentBack, discarded, failed, stopped, done int }
	tests := []struct {
		name string
		runs []Run
		want counts
		usd  float64
	}{
		{"nothing", nil, counts{}, 0},
		{"one of each", []Run{run("a", "T-1", "running", 7), run("b", "T-2", "review", 6), run("c", "T-3", "merged", 5),
			run("d", "T-4", "sent_back", 4), run("e", "T-5", "discarded", 3), run("f", "T-6", "failed", 2)}, counts{6, 1, 1, 1, 1, 1, 1, 0, 0}, 6},
		{"a retry that merged is no failure", []Run{run("a", "T-1", "failed", 5), with(run("b", "T-1", "merged", 4), retryOf("a"))},
			counts{runs: 1, merged: 1}, 2},
		{"a retry listed before its run in the same second", []Run{with(run("b", "T-1", "merged", 5), retryOf("a")), run("a", "T-1", "failed", 5)},
			counts{runs: 1, merged: 1}, 2},
		{"a fix run that failed too is one failure", []Run{with(run("a", "T-1", "failed", 5), reason("gates failed (retried automatically)")),
			with(run("b", "T-1", "failed", 4), retryOf("a"))}, counts{runs: 1, failed: 1}, 2},
		{"a requeued infrastructure failure joins the item's next run", []Run{with(run("a", "T-1", "failed", 5), infra),
			with(run("b", "T-1", "failed", 4), infra), run("c", "T-1", "merged", 3)}, counts{runs: 1, merged: 1}, 3},
		{"requeued and not started yet is open", []Run{with(run("a", "T-1", "failed", 5), infra)}, counts{runs: 1, open: 1}, 1},
		{"an older satellite's requeue is told by its reason", []Run{with(run("a", "T-1", "failed", 5), oldInfra), run("b", "T-1", "merged", 4)},
			counts{runs: 1, merged: 1}, 2},
		{"interrupted and not requeued is a failure of its own", []Run{with(run("a", "T-1", "failed", 5), reason(dispatch.ReasonInterrupted)),
			run("b", "T-1", "merged", 4)}, counts{runs: 2, failed: 1, merged: 1}, 2},
		{"stopped by the owner is no failure, and the next run does not swallow it", []Run{with(run("a", "T-1", "failed", 5), stopped),
			run("b", "T-1", "merged", 4)}, counts{runs: 2, stopped: 1, merged: 1}, 2},
		{"stopped too late: the run reached review", []Run{with(run("a", "T-1", "review", 5), stopped)}, counts{runs: 1, review: 1}, 1},
		{"the work was on the base branch already", []Run{with(run("a", "T-1", "failed", 5), because(dispatch.CauseAlreadyDone))},
			counts{runs: 1, done: 1}, 1},
		{"sent back for a rebase only, then merged", []Run{with(run("a", "T-1", "sent_back", 5), rebase), run("b", "T-1", "merged", 4)},
			counts{runs: 1, merged: 1}, 2},
		{"waiting for the rebase run is open", []Run{with(run("a", "T-1", "sent_back", 5), rebase)}, counts{runs: 1, open: 1}, 1},
		{"sent back, then merged: two task runs", []Run{run("a", "T-1", "sent_back", 5), run("b", "T-1", "merged", 4)},
			counts{runs: 2, merged: 1, sentBack: 1}, 2},
		{"started again by the owner after a failure: two task runs", []Run{run("a", "T-1", "failed", 5), run("b", "T-1", "merged", 4)},
			counts{runs: 2, merged: 1, failed: 1}, 2},
		{"another project's item with the same id is not joined", []Run{with(run("a", "T-1", "failed", 5), infra),
			with(run("b", "T-1", "merged", 4), inProject("p2"))}, counts{runs: 2, open: 1, merged: 1}, 2},
		{"another device's run id is not joined", []Run{run("a", "T-1", "failed", 5),
			with(with(run("b", "T-1", "merged", 4), retryOf("a")), onDevice("laptop"))}, counts{runs: 2, failed: 1, merged: 1}, 2},
		{"a retry whose run is unknown stands alone", []Run{with(run("b", "T-1", "failed", 4), retryOf("gone"))}, counts{runs: 1, failed: 1}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rep := Compute(tt.runs, NewWindow(now, 7, time.UTC))
			g := rep.Totals
			got := counts{g.Runs, g.Open, g.InReview, g.Merged, g.SentBack, g.Discarded, g.Failed, g.Stopped, g.AlreadyDone}
			if got != tt.want || g.USD != tt.usd {
				t.Fatalf("got %+v $%v, want %+v $%v", got, g.USD, tt.want, tt.usd)
			}
			if g.Decided != g.Merged+g.SentBack+g.Discarded+g.Failed {
				t.Errorf("decided = %d", g.Decided)
			}
			weeks := 0
			for _, w := range rep.Weeks {
				weeks += w.Runs
			}
			if weeks != g.Runs {
				t.Errorf("weeks hold %d of %d", weeks, g.Runs)
			}
		})
	}
}

func TestSuccessRateNeedsFiveDecided(t *testing.T) {
	var runs []Run
	for i, st := range []string{"merged", "merged", "merged", "failed", "review", "running"} {
		runs = append(runs, run(string(rune('a'+i)), "T-"+string(rune('1'+i)), st, 10-i))
	}
	w := NewWindow(now, 7, time.UTC)
	if g := Compute(runs, w).Totals; g.Decided != 4 || g.SuccessRate != nil {
		t.Fatalf("4 decided: %+v", g)
	}
	runs = append(runs, run("z", "T-9", "sent_back", 1))
	if g := Compute(runs, w).Totals; g.SuccessRate == nil || math.Abs(*g.SuccessRate-0.6) > 1e-9 {
		t.Fatalf("5 decided: %+v", g)
	}
}

func TestTimeAndCost(t *testing.T) {
	long := with(run("c", "T-3", "failed", 3), func(r *Run) { r.Ended, r.USD = r.Started.Add(40*time.Minute), 6 })
	runs := []Run{
		run("a", "T-1", "failed", 6), with(run("b", "T-1", "merged", 5), retryOf("a")), // 20 min of work, $2
		long,                            // 40 min, $6
		run("d", "T-4", "review", 2),    // 10 min, $1
		run("e", "T-5", "merged", 2),    // 10 min, $1
		run("f", "T-6", "running", 1),   // open: in the total only
		run("g", "R-3", "failed", 1),    // a routine
		run("h", "R-review-T-1", "", 1), // a review
	}
	rep := Compute(runs, NewWindow(now, 30, time.UTC))
	g := rep.Totals
	if g.MedianSec == nil || *g.MedianSec != 15*60 {
		t.Errorf("median = %v", g.MedianSec)
	}
	if g.USD != 11 || g.AvgUSD == nil || *g.AvgUSD != 2.5 || g.USDPerMerged == nil || *g.USDPerMerged != 5.5 {
		t.Errorf("cost = %+v", g)
	}
	if rep.Other != (Other{Runs: 2, USD: 2}) {
		t.Errorf("other = %+v", rep.Other)
	}
}

func TestGroups(t *testing.T) {
	moved := with(run("b", "T-1", "merged", 4), retryOf("a")) // the retry moved to another engine
	moved.Tool, moved.Model, moved.Profile = "claude", "opus", "deepseek"
	first := run("a", "T-1", "failed", 5)
	first.Tool, first.Model = "codex", "gpt-5"
	named := run("c", "T-2", "failed", 3)
	named.ProjectID, named.ProjectKey, named.ProjectName = "x", "laptop/website", "website (laptop)"
	rep := Compute([]Run{first, moved, named, run("d", "T-3", "merged", 2)}, NewWindow(now, 7, time.UTC))
	if len(rep.Projects) != 2 || rep.Projects[0].Key != "p1" || rep.Projects[0].Merged != 2 || rep.Projects[1].Name != "website (laptop)" {
		t.Errorf("projects = %+v", rep.Projects)
	}
	var names []string
	for _, e := range rep.Engines {
		names = append(names, e.Name)
	}
	if got := strings.Join(names, "|"); got != "claude · sonnet|claude (deepseek) · opus" {
		t.Errorf("engines = %s", got)
	}
}

// The window and its weeks are whole calendar days of the budget's zone, not of UTC.
func TestDayBoundary(t *testing.T) {
	at := func(s string) Run {
		ts, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return Run{ID: s, ProjectID: "p", ItemID: s, State: "merged", Started: ts, Ended: ts, USD: 1}
	}
	tests := []struct {
		name, zone string
		run        Run
		in         bool
		week       string
	}{
		{"midnight in Prague is in", "Europe/Prague", at("2026-12-09T23:00:00Z"), true, "2026-12-07"},
		{"a second before is out", "Europe/Prague", at("2026-12-09T22:59:59Z"), false, ""},
		{"the same time is out in UTC", "UTC", at("2026-12-09T23:00:00Z"), false, ""},
		{"Sunday 23:30 UTC is Monday in Prague", "Europe/Prague", at("2026-12-13T23:30:00Z"), true, "2026-12-14"},
		{"and Sunday in UTC", "UTC", at("2026-12-13T23:30:00Z"), true, "2026-12-07"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rep := Compute([]Run{tt.run}, NewWindow(now, 7, zone(t, tt.zone)))
			if (rep.Totals.Runs == 1) != tt.in {
				t.Fatalf("runs = %d", rep.Totals.Runs)
			}
			for _, w := range rep.Weeks {
				if (w.Runs == 1) != (w.Start == tt.week) {
					t.Errorf("week %+v, want the run in %q", w, tt.week)
				}
			}
		})
	}
	// Weeks stay on Mondays across the change to winter time.
	weeks := Compute(nil, NewWindow(now, 90, zone(t, "Europe/Prague"))).Weeks
	if len(weeks) != 14 || weeks[0].Start != "2026-09-14" || weeks[13].Start != "2026-12-14" {
		t.Errorf("weeks = %+v", weeks)
	}
}

func TestLoadRuns(t *testing.T) {
	db := openDB(t)
	ctx := context.Background()
	w := NewWindow(now, 7, time.UTC)
	if runs, cut, err := LoadRuns(ctx, db, w); err != nil || len(runs) != 0 || cut {
		t.Fatalf("empty database: %v %v %v", runs, cut, err)
	}
	add := func(id, item, st, retry string, started time.Time, ended int64) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, ended, usd, retry_of, cause)
			VALUES (?, 'p', ?, 'claude', 'opus', 's', 'b', 'main', '', ?, ?, ?, 0.5, ?, 'stopped')`, id, item, st, started.Unix(), ended, retry); err != nil {
			t.Fatal(err)
		}
	}
	add("ancient", "T-0", "merged", "", now.AddDate(0, 0, -60), 1)
	before := w.From.Add(-time.Minute)
	add("before", "T-1", "failed", "", before, before.Unix()+30)
	add("retry", "T-1", "merged", "before", w.From.Add(time.Minute), w.From.Unix()+120)
	add("in", "T-2", "running", "", now.Add(-time.Hour), 0)
	runs, _, err := LoadRuns(ctx, db, w)
	if err != nil || len(runs) != 3 || runs[0].ID != "before" || !runs[2].Ended.IsZero() || runs[1].RetryOf != "before" || runs[1].Cause != "stopped" {
		t.Fatalf("runs = %+v %v", runs, err)
	}
	// The task run started the day before the window, so its retry inside it does not count here.
	if g := Compute(runs, w).Totals; g.Runs != 1 || g.Open != 1 {
		t.Errorf("totals = %+v", g)
	}
}

func TestDeniedHosts(t *testing.T) {
	db := openDB(t)
	w := NewWindow(now, 7, time.UTC)
	if hs, err := DeniedHosts(context.Background(), db, w); err != nil || hs == nil || len(hs) != 0 {
		t.Fatalf("empty database: %v %v", hs, err)
	}
	add := func(kind, text string, ts time.Time) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO events (ts, kind, text) VALUES (?, ?, ?)`, ts.Unix(), kind, text); err != nil {
			t.Fatal(err)
		}
	}
	add(egress.EventKind, egress.DeniedText("a.example.com"), now.Add(-3*time.Hour))
	add(egress.EventKind, egress.DeniedText("b.example.com:443"), now.Add(-3*time.Hour))
	add(egress.EventKind, egress.DeniedText("b.example.com:443"), now.Add(-time.Hour))
	add(egress.EventKind, egress.DeniedText("old.example.com"), now.AddDate(0, 0, -8))
	add(egress.EventKind, "the proxy started", now)
	add("note", egress.DeniedText("other.example.com"), now)
	hs, err := DeniedHosts(context.Background(), db, w)
	if err != nil || len(hs) != 2 {
		t.Fatalf("%v %v", hs, err)
	}
	if hs[0] != (DeniedHost{"b.example.com:443", 2, "2026-12-16T11:00:00Z"}) || hs[1].Host != "a.example.com" {
		t.Errorf("hosts = %+v", hs)
	}
	for i := range 30 {
		add(egress.EventKind, egress.DeniedText("h"+string(rune('a'+i%26))+string(rune('a'+i/26))+".example.com"), now)
	}
	if hs, _ = DeniedHosts(context.Background(), db, w); len(hs) != maxHosts {
		t.Errorf("listed %d", len(hs))
	}
}
