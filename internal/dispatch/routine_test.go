package dispatch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/gate"
	"baton/internal/projects"
	"baton/internal/routing"
	"baton/internal/settings"
)

func routineJob(p projects.Project) RoutineJob {
	return RoutineJob{RoutineID: 3, ProjectID: p.ID, Name: "Weekly report", Size: "s", Prompt: "Write the report."}
}

func backlogBytes(t *testing.T, p projects.Project) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(p.Path, "BACKLOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A routine run is a run row without an item: it ends done with the agent's message, its cost
// counts in today's spend, the project's BACKLOG.md and branches stay as they were and the
// detached worktree is gone.
func TestRunRoutineLocal(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Small job @agent size:s"))
	before := backlogBytes(t, p)
	r := &fakeRunner{fn: func(_ context.Context, s RunSpec) RunResult {
		if _, err := os.Stat(s.Worktree); err != nil {
			t.Errorf("agent worktree: %v", err)
		}
		return RunResult{USD: 0.75, Summary: "  The report.\nDone.  "}
	}}
	d := f.dispatcher(r, true)
	res, err := d.RunRoutine(context.Background(), routineJob(p))
	if err != nil {
		t.Fatal(err)
	}
	if res.Run.State != StateDone || res.Run.Reason != "" || res.Text != "The report.\nDone." || res.Run.ItemID != "R-3" {
		t.Fatalf("result = %+v", res)
	}
	if res.Run.USD != 0.75 || res.Run.Ended.IsZero() {
		t.Errorf("run = %+v", res.Run)
	}
	if usd, _ := SpentToday(f.db, day); usd != 0.75 {
		t.Errorf("spent today = %v, want 0.75", usd)
	}
	if got := backlogBytes(t, p); got != before {
		t.Errorf("BACKLOG.md changed:\n%s", got)
	}
	specs := r.Specs()
	if len(specs) != 1 || specs[0].Prompt != "Write the report." {
		t.Fatalf("specs = %+v", specs)
	}
	if _, err := os.Stat(specs[0].Worktree); !os.IsNotExist(err) {
		t.Errorf("the worktree is still there: %v", err)
	}
	if out := git(t, p.Path, "branch", "--list"); strings.Contains(out, "baton/") {
		t.Errorf("a branch was left behind: %q", out)
	}
	if out := git(t, p.Path, "worktree", "list", "--porcelain"); strings.Count(out, "worktree ") != 1 {
		t.Errorf("worktrees = %q", out)
	}
}

func TestRunRoutineFailureAndCaps(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD())
	r := &fakeRunner{fn: func(context.Context, RunSpec) RunResult {
		return RunResult{Err: errors.New("boom"), Summary: "partial"}
	}}
	d := f.dispatcher(r, true)
	job := routineJob(p)
	job.CapUSD = 2.5
	job.Model = "claude-opus-5-5"
	res, err := d.RunRoutine(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	if res.Run.State != StateFailed || !strings.Contains(res.Run.Reason, "boom") || res.Run.CapUSD != 2.5 {
		t.Fatalf("run = %+v", res.Run)
	}
	if specs := r.Specs(); len(specs) != 1 || specs[0].CapUSD != 2.5 || specs[0].Model != "claude-opus-5-5" {
		t.Fatalf("specs = %+v", specs)
	}
}

func TestRunRoutineRefusals(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(f *fixture, p projects.Project, d *Dispatcher)
		wantErr error
	}{
		{"every slot busy", func(f *fixture, p projects.Project, _ *Dispatcher) {
			f.cfg.Dispatch.PerProject = 1
			f.insertRun("r-busy", p.ID, "T-9", "claude", StateRunning, day, 0, os.Getpid())
		}, ErrBusy},
		{"dispatch paused", func(f *fixture, _ projects.Project, _ *Dispatcher) {
			if err := settings.Set(f.db, settings.KeyDispatchPaused, "true"); err != nil {
				f.t.Fatal(err)
			}
		}, ErrNotNow},
		{"dispatch disabled", func(f *fixture, _ projects.Project, _ *Dispatcher) { f.cfg.Dispatch.Enabled = false }, ErrNotNow},
		{"host short of memory", func(_ *fixture, _ projects.Project, d *Dispatcher) {
			d.Resources = &Resources{MinMemAvailableMB: 1536, Probe: HostProbe{
				FreeDiskPercent: func(string) (float64, error) { return 50, nil },
				MemAvailableMB:  func() (int64, error) { return 300, nil }}}
		}, ErrNotNow},
		{"daily budget reached", func(f *fixture, p projects.Project, _ *Dispatcher) {
			f.insertRun("r-old", p.ID, "T-0", "claude", "merged", day.Add(-time.Hour), 49.9, 0)
		}, ErrNotNow},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD())
			r := &fakeRunner{}
			d := f.dispatcher(r, true)
			tc.setup(f, p, d)
			d.Cfg = f.cfg
			_, err := d.RunRoutine(context.Background(), routineJob(p))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if len(r.Specs()) != 0 {
				t.Error("an agent started")
			}
		})
	}
}

func TestRunRoutineRefusesUntrackedAndSkipped(t *testing.T) {
	f := newFixture(t)
	untracked := f.repo("beta", projects.TrackIgnored, backlogMD())
	tracked := f.repo("alpha", projects.TrackTracked, backlogMD())
	d := f.dispatcher(&fakeRunner{}, true)
	if _, err := d.RunRoutine(context.Background(), routineJob(untracked)); err == nil {
		t.Error("an untracked project ran")
	}
	d.Skip = func(string) string { return "homed on the server" }
	if _, err := d.RunRoutine(context.Background(), routineJob(tracked)); err == nil || !strings.Contains(err.Error(), "homed on the server") {
		t.Errorf("err = %v", err)
	}
}

// The agent hold of a project (a moved project) does not stop a routine: its creation in the
// browser is the authority.
func TestRunRoutineIgnoresHold(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD())
	d := f.dispatcher(&fakeRunner{fn: func(context.Context, RunSpec) RunResult { return RunResult{Summary: "ok"} }}, true)
	d.Hold = func(string) bool { return true }
	res, err := d.RunRoutine(context.Background(), routineJob(p))
	if err != nil || res.Run.State != StateDone {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

// Server role: the runner gets the request, a bundle the agent made is released and never
// imported, no gate runs in Baton, and the branch does not appear in the project.
func TestRunRoutineRemote(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD())
	fr := newFakeRemote(t)
	fr.agent = func(work string, _ RemoteRequest) RemoteResult {
		if err := os.WriteFile(filepath.Join(work, "x.txt"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, work, "add", "-A")
		git(t, work, "commit", "-q", "-m", "oops")
		return RemoteResult{USD: 1.5, Summary: "report text", Gate: &RemoteGate{Results: []gate.Result{{Check: "x", OK: true}}}}
	}
	d := f.remoteDispatcher(fr)
	res, err := d.RunRoutine(context.Background(), routineJob(p))
	if err != nil {
		t.Fatal(err)
	}
	if res.Run.State != StateDone || res.Text != "report text" || res.Run.USD != 1.5 {
		t.Fatalf("result = %+v", res)
	}
	if len(fr.reqs) != 1 || fr.reqs[0].Prompt != "Write the report." || fr.reqs[0].ClaudeToken != "tok-claude" {
		t.Fatalf("reqs = %+v", fr.reqs)
	}
	if !fr.reqs[0].ReportOnly {
		t.Error("the runner was not told this is a report-only run")
	}
	if len(fr.reqs[0].Gate.Policy) != 0 || len(fr.reqs[0].Gate.Baselines) != 0 {
		t.Errorf("a routine run was sent gate inputs: %+v", fr.reqs[0].Gate)
	}
	if len(fr.released) != 1 || fr.released[0] != res.Run.ID {
		t.Errorf("released = %v", fr.released)
	}
	if out := git(t, p.Path, "branch", "--list"); strings.Contains(out, "routine") {
		t.Errorf("the agent's branch was imported: %q", out)
	}
	if d.Remote == nil || !AgentPath(f.cfg, res.Run.Worktree) {
		t.Errorf("worktree %s is not in the agent home", res.Run.Worktree)
	}
}

// Recovery of an in-process routine run removes the detached worktree Baton died with.
func TestRecoverRemovesTheLeftoverRoutineWorktree(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD())
	wt := filepath.Join(worktreesDir(f.cfg), p.ID, "R-3-aaaaaa")
	if err := os.MkdirAll(filepath.Dir(wt), 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, p.Path, "worktree", "add", "--detach", wt, "HEAD")
	f.insertRun("r-1-aaaaaa", p.ID, "R-3", "claude", StateRunning, day.Add(-5*time.Hour), 0, 0)
	if _, err := f.db.Exec(`UPDATE runs SET worktree = ? WHERE id = ?`, wt, "r-1-aaaaaa"); err != nil {
		t.Fatal(err)
	}
	if n, err := Recover(f.db, f.cfg, day); err != nil || n != 1 {
		t.Fatalf("Recover = %d, %v", n, err)
	}
	if _, err := os.Stat(wt); err == nil {
		t.Error("the leftover worktree is still there")
	}
	if out := git(t, p.Path, "worktree", "list", "--porcelain"); strings.Contains(out, "R-3-aaaaaa") {
		t.Errorf("git still lists the worktree:\n%s", out)
	}
}

// Recovery fails a routine run whose process is gone and never writes to BACKLOG.md for it.
func TestRecoverRoutineRunLeavesBacklogAlone(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Small job @agent size:s"))
	before := backlogBytes(t, p)
	f.insertRun("r-1-aaaaaa", p.ID, "R-3", "claude", StateRunning, day.Add(-5*time.Hour), 0, 0)
	n, err := Recover(f.db, f.cfg, day)
	if err != nil || n != 1 {
		t.Fatalf("Recover = %d, %v", n, err)
	}
	run, err := getRunByID(f.db, "r-1-aaaaaa")
	if err != nil || run.State != StateFailed || run.Reason != ReasonInterrupted {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if got := backlogBytes(t, p); got != before {
		t.Errorf("BACKLOG.md changed:\n%s", got)
	}
	doc, _ := backlog.OpenStore(p.Path).Load()
	if it := doc.Find("T-1"); it == nil || it.Status != backlog.Ready {
		t.Errorf("T-1 = %+v", it)
	}
}

// A tool-less routine run (the autopilot's reviewer) tells the in-process agent and the runner so.
func TestRunRoutineNoTools(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD())
	r := &fakeRunner{fn: func(context.Context, RunSpec) RunResult { return RunResult{Summary: "ok"} }}
	job := routineJob(p)
	job.NoTools = true
	if _, err := f.dispatcher(r, true).RunRoutine(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if specs := r.Specs(); len(specs) != 1 || !specs[0].NoTools {
		t.Fatalf("specs = %+v", specs)
	}
	if specs := r.Specs(); specs[0].CapUSD != f.cfg.Dispatch.ReviewCapUSD {
		t.Fatalf("a tool-less review run's cap = %v, want review_cap_usd %v (T-71)", specs[0].CapUSD, f.cfg.Dispatch.ReviewCapUSD)
	}
	if _, err := f.dispatcher(r, true).RunRoutine(context.Background(), routineJob(p)); err != nil {
		t.Fatal(err)
	}
	if specs := r.Specs(); specs[1].NoTools {
		t.Fatal("an ordinary routine run lost its tools")
	}

	f2 := newFixture(t)
	p2 := f2.repo("alpha", projects.TrackTracked, backlogMD())
	fr := newFakeRemote(t)
	fr.agent = func(string, RemoteRequest) RemoteResult { return RemoteResult{Summary: "ok"} }
	job2 := routineJob(p2)
	job2.NoTools = true
	d2 := f2.remoteDispatcher(fr)
	d2.Remote = &featureRemote{fakeRemote: fr, features: []string{FeatureNoTools, FeatureEgress}, confirm: true}
	if _, err := d2.RunRoutine(context.Background(), job2); err != nil {
		t.Fatal(err)
	}
	if len(fr.reqs) != 1 || !fr.reqs[0].NoTools || !fr.reqs[0].ReportOnly {
		t.Fatalf("remote request = %+v", fr.reqs)
	}
}

// BaseGuard (T-49) is asked with the branch the main tree is on and a refusal stops both a run and a routine
// run before anything starts: a clone left on an old line is never a run's base.
func TestBaseGuardRefusesARunAndARoutine(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Small job @agent size:s"))
	head := git(t, p.Path, "symbolic-ref", "--short", "HEAD")
	r := &fakeRunner{}
	d := f.dispatcher(r, true)
	var asked []string
	d.BaseGuard = func(_ projects.Project, h string) error {
		asked = append(asked, h)
		return errors.New("the server clone is on " + h + " but its base branch is server-production-state")
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err == nil || !strings.Contains(err.Error(), "base branch is server-production-state") {
		t.Fatalf("RunNow = %v", err)
	}
	if _, err := d.RunRoutine(context.Background(), routineJob(p)); err == nil || !strings.Contains(err.Error(), "base branch is server-production-state") {
		t.Fatalf("RunRoutine = %v", err)
	}
	if len(asked) != 2 || asked[0] != head || asked[1] != head {
		t.Fatalf("guard asked with %v, want the checked-out branch %q twice", asked, head)
	}
	if len(r.Specs()) != 0 {
		t.Error("an agent started")
	}
	if out := git(t, p.Path, "branch", "--list"); strings.Contains(out, "baton/") {
		t.Errorf("a branch was made: %q", out)
	}
	// A guard that agrees lets the run through.
	d.BaseGuard = func(projects.Project, string) error { return nil }
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
}

// The reader of finished runs (T-78) never runs on a provider profile: its prompt may hold vault text.
func TestRunRoutineNoProfile(t *testing.T) {
	for name, tc := range map[string]struct {
		chain []routing.Target
		model string // "" = refused
	}{
		"only a profile":                {[]routing.Target{tDeepSeek}, ""},
		"another engine":                {[]routing.Target{tGemini}, ""},
		"a plain Claude fallback works": {[]routing.Target{tDeepSeek, tOpus}, tOpus.Model},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD())
			r := &fakeRunner{}
			d := f.dispatcher(r, true)
			d.Router = &fakeRouter{chains: map[string][]routing.Target{"s/implementer": tc.chain}}
			job := routineJob(p)
			job.Size, job.NoTools, job.NoProfile = "s", true, true
			_, err := d.RunRoutine(context.Background(), job)
			specs := r.Specs()
			if tc.model == "" {
				if !errors.Is(err, ErrNotNow) || len(specs) != 0 {
					t.Fatalf("err = %v, specs = %+v", err, specs)
				}
				return
			}
			if err != nil || len(specs) != 1 || specs[0].Profile != "" || specs[0].Model != tc.model {
				t.Fatalf("err = %v, specs = %+v", err, specs)
			}
		})
	}
}

// However many finished runs it fails to read, the reader is one item to the circuit breaker.
func TestLessonRunsDoNotTripTheBreakerAlone(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD())
	d := f.dispatcher(&fakeRunner{fn: func(context.Context, RunSpec) RunResult {
		return RunResult{Err: errors.New("API error: 529 overloaded")}
	}}, true)
	for _, item := range []string{"T-1", "T-2", "T-3", "T-4"} {
		job := routineJob(p)
		job.ItemID = LessonsItemPrefix + item
		res, err := d.RunRoutine(context.Background(), job)
		if err != nil || res.Infra == "" {
			t.Fatalf("%s: %+v %v", item, res, err)
		}
	}
	if d.BreakerService().Tripped() {
		t.Fatal("the lesson runs tripped the breaker")
	}
}
