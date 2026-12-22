package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"baton/internal/engines"
	"baton/internal/projects"
)

// T-71: a run's cap comes from what runs of that size really cost (twice the 95th percentile),
// never below $1 and never above the size's cap; with too little history the size's cap stays.
func TestAdaptiveCap(t *testing.T) {
	f := newFixture(t)
	a := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:m"))
	b := f.repo("beta", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:m"))
	insert := func(project, id string, usd float64, state string, age time.Duration) {
		f.insertRun(id, project, "T-9", "claude", state, day.Add(-age), usd, 0)
	}
	cases := []struct {
		name   string
		setup  func()
		ceil   float64
		want   float64
		projID string
	}{
		{"no history: the size's cap", func() {}, 8, 8, a.ID},
		{"four runs are too few", func() {
			for i := range 4 {
				insert(a.ID, fmt.Sprintf("r-few-%d", i), 0.2, StateMerged, time.Hour)
			}
		}, 8, 8, a.ID},
		{"cheap history: floor $1", func() {
			insert(a.ID, "r-few-4", 0.2, StateReview, time.Hour)
		}, 8, 1, a.ID},
		{"p95 x2 of the project's runs", func() {
			for i, usd := range []float64{1.0, 1.5, 2.0, 2.5, 3.0} {
				insert(b.ID, fmt.Sprintf("r-b-%d", i), usd, StateMerged, time.Hour)
			}
		}, 8, 6, b.ID},
		{"never above the size's cap", func() {}, 4, 4, b.ID},
	}
	d := f.dispatcher(commitRunner(t), true)
	for _, tc := range cases {
		tc.setup()
		if got := AdaptiveCap(d.DB, tc.projID, "m", tc.ceil, day); got != tc.want {
			t.Errorf("%s: cap = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A project with little history borrows every project's runs of the size; failed runs, routine and
// review runs and old runs do not count.
func TestAdaptiveCapFallsBackToAllProjects(t *testing.T) {
	f := newFixture(t)
	a := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:m"))
	b := f.repo("beta", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:m"))
	for i := range 5 {
		f.insertRun(fmt.Sprintf("r-b-%d", i), b.ID, "T-9", "claude", StateMerged, day.Add(-time.Hour), 1.5, 0)
		// none of these count: failed, a routine run, a review run, two months old
		f.insertRun(fmt.Sprintf("r-x-%d", i), b.ID, "T-9", "claude", StateFailed, day.Add(-time.Hour), 7, 0)
		f.insertRun(fmt.Sprintf("r-r-%d", i), b.ID, "R-3", "claude", StateDone, day.Add(-time.Hour), 7, 0)
		f.insertRun(fmt.Sprintf("r-v-%d", i), b.ID, "R-review-T-1", "claude", StateDone, day.Add(-time.Hour), 7, 0)
		f.insertRun(fmt.Sprintf("r-o-%d", i), b.ID, "T-9", "claude", StateMerged, day.Add(-70*24*time.Hour), 7, 0)
	}
	if got := AdaptiveCap(f.db, a.ID, "m", 8, day); got != 3 {
		t.Fatalf("alpha borrows the pool: cap = %v, want 3", got)
	}
}

// The dispatcher uses the adaptive cap for a new run and in the budget check, unless adaptive caps
// are off or a job brings its own cap.
func TestRunCapUsesHistory(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:m"))
	for i := range 5 {
		f.insertRun(fmt.Sprintf("r-h-%d", i), p.ID, "T-9", "claude", StateMerged, day.Add(-time.Hour), 0.5, 0)
	}
	d := f.dispatcher(commitRunner(t), true)
	c := candidateOf(t, d, p)
	if got := d.runCap(Limits(d.DB, d.Cfg), c); got != 1 {
		t.Fatalf("cap = %v, want the $1 floor", got)
	}
	run, err := d.RunNow(context.Background(), p.ID, "T-1")
	if err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if run.CapUSD != 1 {
		t.Fatalf("run cap = %v, want 1", run.CapUSD)
	}
	d.Cfg.Dispatch.AdaptiveCaps = false
	if got := d.runCap(Limits(d.DB, d.Cfg), c); got != 8 {
		t.Fatalf("adaptive caps off: cap = %v, want the size's 8", got)
	}
	c.cap = 0.5
	d.Cfg.Dispatch.AdaptiveCaps = true
	if got := d.runCap(Limits(d.DB, d.Cfg), c); got != 0.5 {
		t.Fatalf("a job's own cap wins: %v", got)
	}
}

// A run stopped at an adaptive cap below the size's cap is retried once at the size's cap: the
// history guessed low, the task is not at fault.
func TestCapHitRetriesAtSizeCap(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:m"))
	for i := range 5 {
		f.insertRun(fmt.Sprintf("r-h-%d", i), p.ID, "T-9", "claude", StateMerged, day.Add(-time.Hour), 0.5, 0)
	}
	calls := 0
	commit := commitRunner(t)
	r := &fakeRunner{fn: func(ctx context.Context, s RunSpec) RunResult {
		calls++
		if calls == 1 {
			return RunResult{USD: s.CapUSD, Err: errors.New("claude -p: error_max_budget_usd")}
		}
		return commit.fn(ctx, s)
	}}
	d := f.dispatcher(r, true)
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	specs := r.Specs()
	if specs[0].CapUSD != 1 || specs[1].CapUSD != 8 {
		t.Fatalf("caps = %v then %v, want 1 then the size's 8", specs[0].CapUSD, specs[1].CapUSD)
	}
	if it := f.item(p, "T-1"); it.Status.Title() != "In review" {
		t.Fatalf("item = %s, want In review after the retry", it.Status.Title())
	}
	var reason string
	_ = f.db.QueryRow(`SELECT reason FROM runs WHERE retry_of = '' AND item_id = 'T-1'`).Scan(&reason)
	if !strings.Contains(reason, "cost cap") {
		t.Fatalf("first run's reason = %q", reason)
	}
}

// Review m4: only the engine's own error says a run hit its cap; the agent's text does not.
func TestCapHitIsTheEngineError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		text string
		want bool
	}{
		{"claude subtype", errors.New("claude: error_max_budget_usd"), "", true},
		{"watchdog", fmt.Errorf("%w: $1.00 of $1.00", engines.ErrCostCap), "", true},
		{"agent text", errors.New("claude exited with 1"), "I stopped: max_budget reached, budget exceeded, over its cap", false},
		{"other error", errors.New("claude: error_during_execution"), "", false},
	} {
		got := capHitRe.MatchString(tc.err.Error())
		if got != tc.want {
			t.Errorf("%s: cap hit = %v, want %v", tc.name, got, tc.want)
		}
		if tc.text != "" && capHitRe.MatchString(tc.text) {
			t.Errorf("%s: the agent's words read as a cap hit", tc.name)
		}
	}
}
