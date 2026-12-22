package dispatch

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"baton/internal/backlog"
	"baton/internal/breaker"
	"baton/internal/projects"
	"baton/internal/settings"
	"baton/internal/state"
)

// consecutiveFailures is what the breaker counts for a project.
func consecutiveFailures(db *state.DB, projectID string) (int, error) {
	var n int
	err := db.QueryRow(`SELECT consecutive FROM breaker_projects WHERE project_id = ?`, projectID).Scan(&n)
	if err != nil {
		return 0, nil //nolint:nilerr // no row: nothing counted
	}
	return n, nil
}

// commitIn writes name in the worktree and commits it with the run's environment.
func commitIn(t *testing.T, s RunSpec, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.Worktree, name), []byte(s.RunID+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "--no-verify", "-m", "work " + name}} {
		cmd := exec.Command("git", append([]string{"-C", s.Worktree}, args...)...)
		cmd.Env = s.Env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
}

// T-70 (a): a run whose gates fail gets one fix run on the same branch whose prompt carries the gate
// output; when the fix passes the item reaches review, and the first failure never counted for the
// breaker.
func TestGateFailureGetsOneFixRun(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	r := &fakeRunner{}
	r.fn = func(_ context.Context, s RunSpec) RunResult {
		commitIn(t, s, "f-"+s.RunID+".txt")
		return RunResult{USD: 0.1, Summary: "done"}
	}
	d := f.dispatcher(r, true)
	checks := 0
	d.Check = func(context.Context, string) (bool, string) {
		checks++
		if checks == 1 {
			return false, "FAIL go-test   --- FAIL: TestThing (0.00s) want 2 got 3"
		}
		return true, "ok   go-test"
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	specs := r.Specs()
	if len(specs) != 2 {
		t.Fatalf("runs = %d, want the run and one fix run", len(specs))
	}
	fix := specs[1].Prompt
	for _, want := range []string{"want 2 got 3", "only the changes needed for the failing checks"} {
		if !strings.Contains(fix, want) {
			t.Errorf("fix prompt lacks %q:\n%s", want, fix)
		}
	}
	if specs[0].Worktree != specs[1].Worktree {
		t.Errorf("the fix run continues in the same worktree: %s vs %s", specs[0].Worktree, specs[1].Worktree)
	}
	it := f.item(p, "T-1")
	if it.Status != backlog.InReview {
		t.Fatalf("T-1 = %s, want In review", it.Status.Title())
	}
	var retryOf string
	_ = f.db.QueryRow(`SELECT retry_of FROM runs WHERE retry_of != ''`).Scan(&retryOf)
	if retryOf == "" {
		t.Fatal("the fix run records the run it fixes (retry_of)")
	}
	if st, _ := consecutiveFailures(f.db, p.ID); st != 0 {
		t.Fatalf("the fixed failure counted for the breaker: %d", st)
	}
}

// When the fix run fails its gates too, the item is Blocked once (no third run) and that counts.
func TestFailedFixRunBlocks(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s #security"))
	r := &fakeRunner{}
	r.fn = func(_ context.Context, s RunSpec) RunResult {
		commitIn(t, s, "f-"+s.RunID+".txt")
		return RunResult{USD: 0.1, Summary: "done"}
	}
	d := f.dispatcher(r, false)
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if n := len(r.Specs()); n != 2 {
		t.Fatalf("runs = %d, want exactly one fix run even for #security", n)
	}
	it := f.item(p, "T-1")
	if it.Status != backlog.Blocked || !strings.Contains(note(it, backlog.KeyBlocked), "gates failed") {
		t.Fatalf("T-1 = %s %q", it.Status.Title(), note(it, backlog.KeyBlocked))
	}
	if st, _ := consecutiveFailures(f.db, p.ID); st != 1 {
		t.Fatalf("breaker failures = %d, want 1 (the fix run's)", st)
	}
}

// fix_runs = 0 turns the fix loop off.
func TestFixRunsOff(t *testing.T) {
	f := newFixture(t)
	f.cfg.Dispatch.FixRuns = 0
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	r := commitRunner(t)
	d := f.dispatcher(r, false)
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if n := len(r.Specs()); n != 1 {
		t.Fatalf("runs = %d, want 1", n)
	}
}

// T-70 (c) (audit: ftmo-bot T-1 "no commit on branch" although the work existed): an agent that
// names the commit holding the work, on the item's branch from an earlier run, moves the item to
// review through the gate; one that names a commit already on the base branch is Blocked with a
// note that says so; a claim with no commit to check is the usual "no commit".
func TestAlreadyImplemented(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s", "- [ ] T-2 Two @agent size:s", "- [ ] T-3 Three @agent size:s"))
	baseSHA := strings.TrimSpace(git(t, p.Path, "rev-parse", "HEAD"))
	calls := 0
	var first string
	r := &fakeRunner{}
	r.fn = func(_ context.Context, s RunSpec) RunResult {
		calls++
		if calls == 1 {
			commitIn(t, s, "work.txt")
			first = strings.TrimSpace(git(t, s.Worktree, "rev-parse", "HEAD"))
			return RunResult{USD: 0.1, Summary: "done"}
		}
		return RunResult{USD: 0.05, Summary: "Nothing to do: the work is already implemented in " + first[:9] + "."}
	}
	d := f.dispatcher(r, true)
	d.Cfg.Dispatch.FixRuns = 0
	gatePass := false
	d.Check = func(context.Context, string) (bool, string) { return gatePass, "go test" }
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	// The first run's gate failed (a flaky test); the owner runs the item again, and the agent finds its
	// work already on the branch.
	gatePass = true
	if _, err := setItem(f.db, p, "T-1", backlog.Ready, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	it := f.item(p, "T-1")
	if it.Status != backlog.InReview || !strings.Contains(note(it, backlog.KeyEvidence), "already on the branch") {
		t.Fatalf("T-1 = %s, evidence %q", it.Status.Title(), note(it, backlog.KeyEvidence))
	}
	if run, _ := GetRun(f.db, p.ID, "T-1"); !NoNewWork(run) {
		t.Fatalf("the run without a commit of its own is not marked (autopilot would merge it): %+v", run)
	}

	// A commit already on main.
	r.fn = func(_ context.Context, s RunSpec) RunResult {
		return RunResult{USD: 0.05, Summary: "This is already done in commit " + baseSHA[:10] + " on main."}
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-2"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	it = f.item(p, "T-2")
	if it.Status != backlog.Blocked || !strings.Contains(note(it, backlog.KeyBlocked), "already on main") {
		t.Fatalf("T-2 = %s %q", it.Status.Title(), note(it, backlog.KeyBlocked))
	}
	if run, _ := GetRun(f.db, p.ID, "T-2"); run.Cause != CauseAlreadyDone {
		t.Fatalf("cause %q", run.Cause)
	}
	if st, _ := consecutiveFailures(f.db, p.ID); st != 0 {
		t.Fatalf("work already done is no failure for the breaker: %d", st)
	}

	// "already" with no checkable commit: no guessing.
	r.fn = func(_ context.Context, s RunSpec) RunResult {
		return RunResult{USD: 0.05, Summary: "It is already implemented somewhere, I think (deadbeefcafe)."}
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-3"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	it = f.item(p, "T-3")
	if it.Status != backlog.Blocked || !strings.HasPrefix(note(it, backlog.KeyBlocked), "no commit on branch") {
		t.Fatalf("T-3 = %s %q", it.Status.Title(), note(it, backlog.KeyBlocked))
	}
}

// T-70 (b), (d): the prompt sends the agent to baton-gate, a local run finds it on PATH with the
// run's gate inputs, and agent telemetry is off in the run's environment.
func TestAgentGateToolAndNoTelemetry(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	r := commitRunner(t)
	d := f.dispatcher(r, true)
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	s := r.Specs()[0]
	if !strings.Contains(s.Prompt, "`"+GateTool+"`") {
		t.Fatalf("prompt does not name %s:\n%s", GateTool, s.Prompt)
	}
	for _, kv := range NoTelemetryEnv {
		if !slices.Contains(s.Env, kv) {
			t.Errorf("env lacks %s", kv)
		}
	}
	var path string
	for _, kv := range s.Env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
		}
	}
	found := ""
	for _, dir := range filepath.SplitList(path) {
		if fi, err := os.Stat(filepath.Join(dir, GateTool)); err == nil && fi.Mode()&0o100 != 0 {
			found = filepath.Join(dir, GateTool)
		}
	}
	if found == "" {
		t.Fatalf("%s not on the run's PATH %q", GateTool, path)
	}
	script, _ := os.ReadFile(found)
	inputs := filepath.Join(filepath.Dir(filepath.Dir(found)), GateInputsFile)
	if !strings.Contains(string(script), "check --inputs") || !strings.Contains(string(script), inputs) {
		t.Fatalf("script = %s", script)
	}
	b, err := os.ReadFile(inputs)
	if err != nil || !strings.Contains(string(b), `"base"`) {
		t.Fatalf("gate inputs: %v %s", err, b)
	}
}

// T-70 (c) in the server role: the runner gated the branch's earlier work (no bundle); Baton moves
// the item to review on it.
func TestAlreadyImplementedRemote(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	fr := newFakeRemote(t)
	d := f.remoteDispatcher(fr)
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	first, err := GetRun(f.db, p.ID, "T-1")
	if err != nil || first.State != StateReview {
		t.Fatalf("first run = %+v %v", first, err)
	}
	tip := strings.TrimSpace(git(t, p.Path, "rev-parse", "refs/heads/"+first.Branch))
	// The first run ended failed (its import or gate broke after the commit); the owner runs it again.
	if _, err := setItem(f.db, p, "T-1", backlog.Ready, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE runs SET state = ? WHERE id = ?`, StateFailed, first.ID); err != nil {
		t.Fatal(err)
	}
	fr.agent = func(string, RemoteRequest) RemoteResult {
		return RemoteResult{USD: 0.05, Summary: "Already implemented in " + tip[:8] + ".", Gate: &RemoteGate{Results: nil}}
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if fr.reqs[1].Gate.Base == fr.reqs[1].StartSHA {
		t.Fatalf("the second run's gate base is its start: %+v", fr.reqs[1].Gate)
	}
	it := f.item(p, "T-1")
	if it.Status != backlog.InReview || !strings.Contains(note(it, backlog.KeyEvidence), "already on the branch") {
		t.Fatalf("T-1 = %s %q %q", it.Status.Title(), note(it, backlog.KeyEvidence), note(it, backlog.KeyBlocked))
	}
}

// Review M4: a fix run is an automatic start. When the project's agents were put on hold, a deploy
// drains, or the global breaker tripped while the run worked, it does not start; the item is
// Blocked saying why.
func TestFixRunRespectsHoldDrainAndBreaker(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		during     func(f *fixture, d *Dispatcher, held *atomic.Bool)
	}{
		{"hold", ReasonAgentsHeld, func(_ *fixture, _ *Dispatcher, held *atomic.Bool) { held.Store(true) }},
		{"drain", ReasonDrain, func(f *fixture, _ *Dispatcher, _ *atomic.Bool) {
			if err := settings.Set(f.db, settings.KeyDrain, "true"); err != nil {
				t.Fatal(err)
			}
		}},
		{"breaker", ReasonBreaker, func(_ *fixture, d *Dispatcher, _ *atomic.Bool) {
			for range 5 {
				d.br().RecordFailure("other", "api down", breaker.KindInfra)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
			r := commitRunner(t)
			d := f.dispatcher(r, false)
			var held atomic.Bool
			d.Hold = func(string) bool { return held.Load() }
			d.Check = func(context.Context, string) (bool, string) {
				tc.during(f, d, &held)
				return false, "FAIL go test"
			}
			if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
				t.Fatal(err)
			}
			d.Wait()
			if n := len(r.Specs()); n != 1 {
				t.Fatalf("runs = %d, want no fix run", n)
			}
			it := f.item(p, "T-1")
			if it.Status != backlog.Blocked || !strings.Contains(note(it, backlog.KeyBlocked), tc.want) {
				t.Fatalf("T-1 = %s %q", it.Status.Title(), note(it, backlog.KeyBlocked))
			}
		})
	}
}

// Review M2: the agent of a sent-back item says the work is already done without changing anything:
// that is the work the owner sent back. Blocked, the Feedback note stays, and nothing reaches review.
func TestAlreadyDoneIsNoAnswerToFeedback(t *testing.T) {
	for _, state := range []string{StateSentBack, StateDiscarded} {
		t.Run(state, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
			var first string
			r := &fakeRunner{}
			r.fn = func(_ context.Context, s RunSpec) RunResult {
				if first == "" {
					commitIn(t, s, "work.txt")
					first = strings.TrimSpace(git(t, s.Worktree, "rev-parse", "HEAD"))
					return RunResult{USD: 0.1, Summary: "done"}
				}
				return RunResult{USD: 0.05, Summary: "This is already implemented in " + first[:9] + "."}
			}
			d := f.dispatcher(r, true)
			if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
				t.Fatal(err)
			}
			d.Wait()
			if _, err := setItem(f.db, p, "T-1", backlog.Ready, nil, map[string]string{backlog.KeyFeedback: "the button is still missing"}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.Exec(`UPDATE runs SET state = ? WHERE item_id = 'T-1'`, state); err != nil {
				t.Fatal(err)
			}
			if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
				t.Fatal(err)
			}
			d.Wait()
			it := f.item(p, "T-1")
			if it.Status != backlog.Blocked || !strings.Contains(note(it, backlog.KeyBlocked), "the work you sent back") {
				t.Fatalf("T-1 = %s %q", it.Status.Title(), note(it, backlog.KeyBlocked))
			}
			if note(it, backlog.KeyFeedback) != "the button is still missing" {
				t.Fatalf("the feedback note was cleared: %+v", it.Notes)
			}
		})
	}
}
