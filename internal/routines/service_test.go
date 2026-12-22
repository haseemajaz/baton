package routines

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/dispatch"
	"baton/internal/projects"
)

func TestCreateValidation(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	untracked := f.repo("beta", "private")
	if err := projects.SetTrack(f.db, untracked.ID, projects.TrackIgnored); err != nil {
		t.Fatal(err)
	}
	valid := f.report(p)
	tests := []struct {
		name   string
		mutate func(in *Input)
		ok     bool
	}{
		{"valid report", func(*Input) {}, true},
		{"valid plan", func(in *Input) { *in = f.plan(p) }, true},
		{"no name", func(in *Input) { in.Name = "  " }, false},
		{"long name", func(in *Input) { in.Name = strings.Repeat("x", MaxNameRunes+1) }, false},
		{"digest kind is not creatable", func(in *Input) { in.Kind = KindDigest }, false},
		{"unknown kind", func(in *Input) { in.Kind = "shell" }, false},
		{"unknown project", func(in *Input) { in.ProjectID = "nope" }, false},
		{"untracked project", func(in *Input) { in.ProjectID = untracked.ID }, false},
		{"no project", func(in *Input) { in.ProjectID = "" }, false},
		{"bad size", func(in *Input) { in.Size = "xl" }, false},
		{"model with a space", func(in *Input) { in.Model = "claude opus; rm -rf" }, false},
		{"model id", func(in *Input) { in.Model = "claude-sonnet-5-5" }, true},
		{"bad schedule", func(in *Input) { in.Schedule = Schedule{Kind: Daily, Time: "25:00"} }, false},
		{"negative run cap", func(in *Input) { in.CapRunUSD = -1 }, false},
		{"huge run cap", func(in *Input) { in.CapRunUSD = 51 }, false},
		{"run cap above day cap", func(in *Input) { in.CapRunUSD, in.CapDayUSD = 5, 2 }, false},
		{"caps", func(in *Input) { in.CapRunUSD, in.CapDayUSD = 2, 6 }, true},
		{"too long instructions", func(in *Input) { in.Instructions = strings.Repeat("x", MaxInstructions+1) }, false},
		{"plan without target", func(in *Input) { *in = f.plan(p); in.ReadyTarget = 0 }, false},
		{"plan target too high", func(in *Input) { *in = f.plan(p); in.ReadyTarget = MaxReadyTarget + 1 }, false},
		{"plan max new above target", func(in *Input) { *in = f.plan(p); in.ReadyTarget, in.MaxNew = 2, 3 }, false},
		{"plan max new too high", func(in *Input) { *in = f.plan(p); in.ReadyTarget, in.MaxNew = 10, MaxNewPerRun+1 }, false},
		{"a report ignores plan fields", func(in *Input) { in.ReadyTarget, in.MaxNew, in.Autostart = 99, 99, true }, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := valid
			tc.mutate(&in)
			r, err := f.svc.Create("alex@example.invalid", in)
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok=%v", err, tc.ok)
			}
			if err != nil && !errors.Is(err, ErrInvalid) {
				t.Errorf("err %v does not wrap ErrInvalid", err)
			}
			if err == nil && in.Kind == KindReport && (r.ReadyTarget != 0 || r.Autostart) {
				t.Errorf("a report kept plan fields: %+v", r)
			}
		})
	}
}

func TestCreateLimitAndAudit(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	for range MaxRoutines {
		f.create(f.report(p))
	}
	if _, err := f.svc.Create("alex@example.invalid", f.report(p)); !errors.Is(err, ErrTooMany) {
		t.Fatalf("err = %v, want ErrTooMany", err)
	}
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = 'routine' AND text LIKE '%created%alex@example.invalid'`).Scan(&n); err != nil || n != MaxRoutines {
		t.Errorf("audit events = %d, %v", n, err)
	}
}

func TestCreateSetsNextRunInPrague(t *testing.T) {
	f := newFixture(t) // Monday 2026-12-21 10:00
	p := f.repo("alpha", "private")
	r := f.create(f.report(p)) // Saturdays 10:00
	want := time.Date(2026, 12, 26, 10, 0, 0, 0, f.clock.Location())
	if !r.NextRun.Equal(want) {
		t.Errorf("next run = %v, want %v", r.NextRun, want)
	}
}

func TestTickFiresDueOnceAndSchedulesTheNext(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.plan(p)) // hourly 06:15-23:15; now 10:00 so next is 10:15
	f.tick()
	if len(f.run.Jobs()) != 0 {
		t.Fatal("fired before its time")
	}
	f.at(10, 15)
	f.tick()
	f.tick() // a second scan in the same minute does nothing
	if n := len(f.runsOf(r.ID)); n != 1 {
		t.Fatalf("%d firings, want 1", n)
	}
	got, _ := f.svc.Get(r.ID)
	if want := time.Date(2026, 12, 21, 11, 15, 0, 0, f.clock.Location()); !got.NextRun.Equal(want) {
		t.Errorf("next run = %v, want %v", got.NextRun, want)
	}
}

// Two scans that both saw the routine due (two ticks, two processes) fire it once.
func TestClaimIsExclusive(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	next := r.NextRun
	var wins int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if claim(f.db, r.ID, next, next.Add(7*24*time.Hour)) {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Errorf("%d winners, want 1", wins)
	}
}

// A routine due while Baton was down fires once at start, not once per missed slot.
func TestMissedScheduleRunsOnce(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.plan(p)) // hourly
	f.advance(3 * 24 * time.Hour)
	f.at(9, 0)
	f.tick()
	runs := f.runsOf(r.ID)
	if len(runs) != 1 || runs[0].Origin != OriginMissed {
		t.Fatalf("runs after the downtime = %+v", runs)
	}
	f.tick()
	if n := len(f.runsOf(r.ID)); n != 1 {
		t.Errorf("%d firings after a second scan, want 1", n)
	}
	got, _ := f.svc.Get(r.ID)
	if want := time.Date(2026, 12, 24, 9, 15, 0, 0, f.clock.Location()); !got.NextRun.Equal(want) {
		t.Errorf("next run = %v, want %v (computed from now, not from the missed slot)", got.NextRun, want)
	}
}

func TestOnTimeFiringIsNotMissed(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.plan(p))
	f.at(10, 15)
	f.advance(20 * time.Second)
	f.tick()
	if runs := f.runsOf(r.ID); len(runs) != 1 || runs[0].Origin != OriginSchedule {
		t.Fatalf("runs = %+v", runs)
	}
}

func TestPausedNeverFiresAndResumeDoesNotReplay(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.plan(p))
	if _, err := f.svc.SetPaused("alex@example.invalid", r.ID, true); err != nil {
		t.Fatal(err)
	}
	f.advance(5 * time.Hour)
	f.tick()
	if n := len(f.runsOf(r.ID)); n != 0 {
		t.Fatalf("a paused routine fired %d time(s)", n)
	}
	got, _ := f.svc.Get(r.ID)
	if !got.Paused || !got.NextRun.IsZero() {
		t.Errorf("paused routine = %+v", got)
	}
	got, err := f.svc.SetPaused("alex@example.invalid", r.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if !got.NextRun.After(*f.clock) {
		t.Errorf("resumed next run %v is not in the future (now %v)", got.NextRun, *f.clock)
	}
	f.tick()
	if n := len(f.runsOf(r.ID)); n != 0 {
		t.Errorf("resume replayed %d firing(s)", n)
	}
}

func TestEditRecomputesNextRun(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	in := f.report(p)
	in.Schedule = Schedule{Kind: Daily, Time: "12:00"}
	in.Name = "  Renamed   report "
	got, err := f.svc.Update("alex@example.invalid", r.ID, in)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 12, 21, 12, 0, 0, 0, f.clock.Location()); !got.NextRun.Equal(want) || got.Name != "Renamed report" {
		t.Errorf("after edit: %+v", got)
	}
	if _, err := f.svc.Update("x", 999, in); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown id: %v", err)
	}
	in.ProjectID = "nope"
	if _, err := f.svc.Update("x", r.ID, in); !errors.Is(err, ErrInvalid) {
		t.Errorf("unknown project: %v", err)
	}
}

func TestBuiltinDigestRules(t *testing.T) {
	f := newFixture(t)
	if err := f.svc.SeedBuiltins(true); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SeedBuiltins(true); err != nil { // idempotent
		t.Fatal(err)
	}
	rs, _ := f.svc.List()
	if len(rs) != 1 || rs[0].Builtin != BuiltinDigest || rs[0].Paused {
		t.Fatalf("seeded: %+v", rs)
	}
	if want := time.Date(2026, 12, 21, 20, 0, 0, 0, f.clock.Location()); !rs[0].NextRun.Equal(want) {
		t.Errorf("digest next run = %v, want 20:00", rs[0].NextRun)
	}
	if err := f.svc.Delete("x", rs[0].ID); !errors.Is(err, ErrBuiltin) {
		t.Errorf("deleting the digest: %v", err)
	}
	// Only its schedule changes; a name or kind in the input is ignored.
	got, err := f.svc.Update("x", rs[0].ID, Input{Name: "hacked", Kind: KindPlan, Schedule: Schedule{Kind: Daily, Time: "07:30"}})
	if err != nil || got.Name != "Daily digest" || got.Kind != KindDigest || got.Schedule.Time != "07:30" {
		t.Errorf("update digest: %+v, %v", got, err)
	}
	// Local role: seeded paused.
	g := newFixture(t)
	if err := g.svc.SeedBuiltins(false); err != nil {
		t.Fatal(err)
	}
	if rs, _ := g.svc.List(); len(rs) != 1 || !rs[0].Paused || !rs[0].NextRun.IsZero() {
		t.Errorf("local digest: %+v", rs)
	}
}

func TestRunNow(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	if err := f.svc.RunNow(context.Background(), "alex@example.invalid", r.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.Wait()
	runs := f.runsOf(r.ID)
	if len(runs) != 1 || runs[0].Origin != OriginManual || runs[0].State != RunDone || runs[0].Result != "the report" || runs[0].USD != 0.5 {
		t.Fatalf("runs = %+v", runs)
	}
	got, _ := f.svc.Get(r.ID)
	if !got.NextRun.Equal(r.NextRun) {
		t.Errorf("run now moved the schedule: %v -> %v", r.NextRun, got.NextRun)
	}
	if err := f.svc.RunNow(context.Background(), "x", 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown id: %v", err)
	}
}

func TestRunNowRefusedWhileRunning(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	release := make(chan struct{})
	started := make(chan struct{})
	f.run.fn = func(job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
		close(started)
		<-release
		return done(job, 0.1, "late"), nil
	}
	if err := f.svc.RunNow(context.Background(), "x", r.ID); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := f.svc.RunNow(context.Background(), "x", r.ID); !errors.Is(err, ErrRunning) {
		t.Errorf("second run now: %v", err)
	}
	// A scheduled firing meanwhile is recorded as skipped, not run twice.
	f.at(10, 0)
	g, _ := f.svc.Get(r.ID)
	g.NextRun = f.clock.Add(-time.Minute)
	if err := updateRoutine(f.db, g); err != nil {
		t.Fatal(err)
	}
	f.svc.Tick(context.Background())
	close(release)
	f.svc.Wait()
	var skipped, doneN int
	for _, run := range f.runsOf(r.ID) {
		switch run.State {
		case RunSkipped:
			skipped++
			if !strings.Contains(run.Reason, "still running") {
				t.Errorf("skip reason = %q", run.Reason)
			}
		case RunDone:
			doneN++
		}
	}
	if skipped != 1 || doneN != 1 {
		t.Errorf("skipped %d done %d, want 1 and 1", skipped, doneN)
	}
}

func TestDeferredWhenNoAgentSlot(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.plan(p))
	f.at(10, 15)
	busy := true
	f.run.fn = func(job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
		if busy {
			return dispatch.RoutineResult{}, dispatch.ErrBusy
		}
		return done(job, 0.2, `{"tasks":[]}`), nil
	}
	f.tick()
	if n := len(f.runsOf(r.ID)); n != 0 {
		t.Fatalf("a refused start left %d row(s)", n)
	}
	got, _ := f.svc.Get(r.ID)
	if got.NextRun.After(*f.clock) {
		t.Errorf("next run %v moved on although nothing ran", got.NextRun)
	}
	busy = false
	f.advance(30 * time.Second)
	f.tick()
	if n := len(f.runsOf(r.ID)); n != 1 {
		t.Errorf("%d firings after a slot freed, want 1", n)
	}
}

func TestSkippedWhenDispatcherRefuses(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.plan(p))
	f.at(10, 15)
	// The real dispatcher wraps with %w; mimic it.
	f.run.fn = func(dispatch.RoutineJob) (dispatch.RoutineResult, error) {
		return dispatch.RoutineResult{}, wrapNotNow("budget reached")
	}
	f.tick()
	runs := f.runsOf(r.ID)
	if len(runs) != 1 || runs[0].State != RunSkipped || runs[0].Reason != "budget reached" {
		t.Fatalf("runs = %+v", runs)
	}
	got, _ := f.svc.Get(r.ID)
	if !got.NextRun.After(*f.clock) {
		t.Errorf("the schedule did not move on: %v", got.NextRun)
	}
	if len(f.sent.all()) != 0 {
		t.Errorf("a skip was announced: %v", f.sent.all())
	}
}

func wrapNotNow(why string) error { return &wrapped{why} }

type wrapped struct{ why string }

func (w *wrapped) Error() string { return dispatch.ErrNotNow.Error() + ": " + w.why }
func (w *wrapped) Unwrap() error { return dispatch.ErrNotNow }

func TestDayCap(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	in := f.plan(p)
	in.CapRunUSD, in.CapDayUSD = 1, 2.5
	r := f.create(in)
	for _, tc := range []struct {
		h, m  int
		state string
	}{{10, 15, RunDone}, {11, 15, RunDone}, {12, 15, RunSkipped}} {
		f.at(tc.h, tc.m)
		f.run.fn = func(job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
			return done(job, 1, `{"tasks":[]}`), nil
		}
		f.tick()
		runs := f.runsOf(r.ID)
		if runs[0].State != tc.state {
			t.Fatalf("%d:%d firing = %s (%s), want %s", tc.h, tc.m, runs[0].State, runs[0].Reason, tc.state)
		}
	}
	if runs := f.runsOf(r.ID); !strings.Contains(runs[0].Reason, "daily cap") {
		t.Errorf("skip reason = %q", runs[0].Reason)
	}
	if n := len(f.run.Jobs()); n != 2 {
		t.Errorf("%d agent runs, want 2", n)
	}
	// Tomorrow the day's spend starts again.
	f.advance(24 * time.Hour)
	f.at(10, 15)
	f.tick()
	if runs := f.runsOf(r.ID); runs[0].State != RunDone {
		t.Errorf("next day firing = %s (%s)", runs[0].State, runs[0].Reason)
	}
}

func TestJobCarriesTheRoutinesSettings(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	in := f.report(p)
	in.Model, in.CapRunUSD, in.Size = "claude-opus-5-5", 3, "l"
	r := f.create(in)
	if err := f.svc.RunNow(context.Background(), "x", r.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.Wait()
	jobs := f.run.Jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs = %+v", jobs)
	}
	j := jobs[0]
	if j.RoutineID != r.ID || j.ProjectID != p.ID || j.Size != "l" || j.Model != "claude-opus-5-5" || j.CapUSD != 3 {
		t.Errorf("job = %+v", j)
	}
	for _, want := range []string{"Research the market.", "throw-away copy", "never push", "Never edit BACKLOG.md"} {
		if !strings.Contains(j.Prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
}

func TestFailedRunsAndEmptyAnswer(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	tests := []struct {
		name   string
		answer func(job dispatch.RoutineJob) (dispatch.RoutineResult, error)
		reason string
	}{
		{"agent failed", func(job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
			res := done(job, 0.7, "partial")
			res.Run.State, res.Run.Reason = dispatch.StateFailed, "timeout after 45 min"
			return res, nil
		}, "timeout after 45 min"},
		{"no answer", func(job dispatch.RoutineJob) (dispatch.RoutineResult, error) { return done(job, 0.1, ""), nil }, "no answer"},
		{"runner error", func(dispatch.RoutineJob) (dispatch.RoutineResult, error) {
			return dispatch.RoutineResult{}, errors.New("disk full")
		}, "disk full"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f.run.fn = tc.answer
			if err := f.svc.RunNow(context.Background(), "x", r.ID); err != nil {
				t.Fatal(err)
			}
			f.svc.Wait()
			got := f.runsOf(r.ID)[0]
			if got.State != RunFailed || !strings.Contains(got.Reason, tc.reason) {
				t.Errorf("run = %+v", got)
			}
		})
	}
}

func TestNoRunnerFails(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	f.svc.Runner = nil
	if err := f.svc.RunNow(context.Background(), "x", r.ID); !errors.Is(err, ErrNotStarted) || !strings.Contains(err.Error(), "no agent runner") {
		t.Fatalf("RunNow = %v, want the reason it did not start", err)
	}
	f.svc.Wait()
	if got := f.runsOf(r.ID)[0]; got.State != RunFailed || !strings.Contains(got.Reason, "no agent runner") {
		t.Errorf("run = %+v", got)
	}
}

func TestProjectGoneSkips(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	if err := projects.SetTrack(f.db, p.ID, projects.TrackIgnored); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RunNow(context.Background(), "x", r.ID); !errors.Is(err, ErrSkipped) || !strings.Contains(err.Error(), "not a tracked git project") {
		t.Fatalf("RunNow = %v, want a refusal that says why", err)
	}
	f.svc.Wait()
	if got := f.runsOf(r.ID)[0]; got.State != RunSkipped || !strings.Contains(got.Reason, "not a tracked git project") || len(f.run.Jobs()) != 0 {
		t.Errorf("run = %+v, jobs %d", got, len(f.run.Jobs()))
	}
}

func TestReconcileFailsOrphans(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	if _, err := startRun(f.db, r.ID, OriginSchedule, *f.clock); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if got := f.runsOf(r.ID)[0]; got.State != RunFailed || !strings.Contains(got.Reason, "restarted") {
		t.Errorf("run = %+v", got)
	}
}

func TestDeleteRemovesHistory(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	if err := f.svc.RunNow(context.Background(), "x", r.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.Wait()
	if err := f.svc.Delete("alex@example.invalid", r.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM routine_runs`).Scan(&n)
	if n != 0 {
		t.Errorf("%d run rows left", n)
	}
	if err := f.svc.Delete("x", r.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second delete: %v", err)
	}
}

// T-47: Run now reports a failure from before the dispatcher admitted the run; after admission the
// run is started and its failure is only recorded (TestFailedRunsAndEmptyAnswer).
func TestRunNowFailedBeforeAdmission(t *testing.T) {
	tests := []struct {
		name, reason string
		breakIt      func(f *fixture, p projects.Project)
		kind         func(f *fixture, p projects.Project) Input
	}{
		{"worktree error", "worktree: no space", func(f *fixture, _ projects.Project) {
			f.run.refuse = func(dispatch.RoutineJob) error { return errors.New("dispatch: worktree: no space") }
		}, (*fixture).report},
		{"unreadable backlog", "backlog:", func(f *fixture, p projects.Project) {
			path := filepath.Join(p.Path, "BACKLOG.md")
			if err := os.Remove(path); err != nil {
				f.t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o755); err != nil {
				f.t.Fatal(err)
			}
		}, (*fixture).plan},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", "private")
			r := f.create(tc.kind(f, p))
			tc.breakIt(f, p)
			err := f.svc.RunNow(context.Background(), "x", r.ID)
			if !errors.Is(err, ErrNotStarted) || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("RunNow = %v", err)
			}
			f.svc.Wait()
			if got := f.runsOf(r.ID)[0]; got.State != RunFailed {
				t.Errorf("run = %+v", got)
			}
		})
	}
}
