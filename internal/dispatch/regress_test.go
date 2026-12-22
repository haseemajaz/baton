package dispatch

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/projects"
)

// shortRunner runs the real inner runner with a short agent timeout; before
// (optional) runs first with the final spec.
type shortRunner struct {
	inner   Runner
	timeout time.Duration
	before  func(s RunSpec)
}

func (r shortRunner) Run(ctx context.Context, s RunSpec) RunResult {
	s.Timeout = r.timeout
	if r.before != nil {
		r.before(s)
	}
	return r.inner.Run(ctx, s)
}

// TestKilledRunIsCharged (B1): a claude run killed at its timeout prints no
// total_cost_usd; it must be charged its session's usage, or its cap when no
// usage was ingested yet, never $0.
func TestKilledRunIsCharged(t *testing.T) {
	fakeBin(t, "claude", `cat >/dev/null
sleep 30
echo '{"type":"result","subtype":"success","is_error":false,"result":"x","total_cost_usd":1.5}'
`)
	tests := []struct {
		name    string
		usage   bool
		wantUSD float64
	}{
		{"no usage rows: cap", false, 3},
		{"usage rows: their price", true, 2}, // 1M sonnet-5-5 input tokens at $2/M
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Slow thing @agent size:s"))
			r := shortRunner{inner: ClaudeRunner{Bin: "claude"}, timeout: 300 * time.Millisecond}
			if tc.usage {
				r.before = func(s RunSpec) {
					if _, err := f.db.Exec(`INSERT INTO usage (tool, session, msg_key, model, ts, input) VALUES ('claude', ?, 'm1', 'claude-sonnet-5-5', 0, 1000000)`,
						s.SessionID); err != nil {
						t.Error(err)
					}
				}
			}
			d := f.dispatcher(r, true)
			d.NoAutoRetry = true // the charge of one killed run, not of its retry
			if _, err := d.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			d.Wait()
			run, err := GetRun(f.db, p.ID, "T-1")
			if err != nil {
				t.Fatal(err)
			}
			if run.State != StateFailed || !strings.HasPrefix(run.Reason, "timeout after") {
				t.Fatalf("run = %+v", run)
			}
			if math.Abs(run.USD-tc.wantUSD) > 1e-9 {
				t.Fatalf("usd = %v, want %v", run.USD, tc.wantUSD)
			}
			if spent, _ := SpentToday(f.db, day); math.Abs(spent-tc.wantUSD) > 1e-9 {
				t.Fatalf("spent today = %v, want %v", spent, tc.wantUSD)
			}
		})
	}
}

// gatedDispatcher's runner commits like commitRunner, then reports a dead agent pid (the
// agent exited) and blocks in the gates until release is closed.
func gatedDispatcher(t *testing.T, f *fixture, pass bool) (d *Dispatcher, inGates, release chan struct{}) {
	t.Helper()
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	commit := commitRunner(t)
	r := &fakeRunner{fn: func(ctx context.Context, s RunSpec) RunResult {
		res := commit.fn(ctx, s)
		s.OnStart(dead.Process.Pid)
		return res
	}}
	d = f.dispatcher(r, pass)
	inGates, release = make(chan struct{}), make(chan struct{})
	d.Check = func(context.Context, string) (bool, string) {
		close(inGates)
		<-release
		if pass {
			return true, "ok   go test"
		}
		return false, "FAIL go test"
	}
	return d, inGates, release
}

// TestGatePhaseSurvivesOtherProcess (M1): while the owner runs the gates the
// agent pid is dead; another dispatcher's recovery must leave the run alone.
func TestGatePhaseSurvivesOtherProcess(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent size:s"))
	d1, inGates, release := gatedDispatcher(t, f, true)
	if _, err := d1.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-inGates
	other := f.dispatcher(commitRunner(t), true) // e.g. `baton dispatch tick`
	if _, err := other.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n, err := Recover(f.db, f.cfg, day); err != nil || n != 0 {
		t.Fatalf("Recover failed %d runs (%v)", n, err)
	}
	run, _ := GetRun(f.db, p.ID, "T-1")
	if run.State != StateRunning || f.item(p, "T-1").Status != backlog.InProgress {
		t.Fatalf("run in gate phase was touched: %+v, item %v", run, f.item(p, "T-1").Status)
	}
	close(release)
	d1.Wait()
	if run, _ := GetRun(f.db, p.ID, "T-1"); run.State != StateReview || f.item(p, "T-1").Status != backlog.InReview {
		t.Fatalf("after gates: run %+v, item %v", run, f.item(p, "T-1").Status)
	}
}

// TestFinishKeepsRunEndedElsewhere (M1): when another process failed the run
// and blocked the item meanwhile, the owner's finish must change neither.
func TestFinishKeepsRunEndedElsewhere(t *testing.T) {
	for _, pass := range []bool{true, false} {
		t.Run(map[bool]string{true: "gates pass", false: "gates fail"}[pass], func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent size:s"))
			d1, inGates, release := gatedDispatcher(t, f, pass)
			if _, err := d1.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			<-inGates
			run, _ := GetRun(f.db, p.ID, "T-1")
			if _, err := f.db.Exec(`UPDATE runs SET state = 'failed', reason = 'run interrupted' WHERE id = ?`, run.ID); err != nil {
				t.Fatal(err)
			}
			if err := backlog.OpenStore(p.Path).Update(func(doc *backlog.Document) error {
				if err := doc.Move("T-1", backlog.Blocked); err != nil {
					return err
				}
				return doc.SetNote("T-1", backlog.KeyBlocked, "run interrupted elsewhere")
			}); err != nil {
				t.Fatal(err)
			}
			close(release)
			d1.Wait()
			run, _ = GetRun(f.db, p.ID, "T-1")
			it := f.item(p, "T-1")
			if run.State != StateFailed || run.Reason != ReasonInterrupted {
				t.Fatalf("run overwritten: %+v", run)
			}
			if it.Status != backlog.Blocked || note(it, backlog.KeyBlocked) != "run interrupted elsewhere" {
				t.Fatalf("item overwritten: %v %+v", it.Status, it.Notes)
			}
		})
	}
}

// TestHandMovedReviewRunsDoNotHoldProject (M2): with max_unreviewed=1 a run
// whose item was moved out of In review by hand neither holds the project
// nor stays in review forever.
func TestHandMovedReviewRunsDoNotHoldProject(t *testing.T) {
	f := newFixture(t)
	f.cfg.Dispatch.MaxUnreviewed = 1
	p := f.repo("alpha", projects.TrackTracked, "# Backlog\n\n## Ready\n\n- [ ] T-2 Next job @agent size:s\n\n"+
		"## In review\n\n- [ ] T-1 Waits for review @agent\n\n## Blocked\n\n- [ ] T-3 Was in review @agent\n")
	f.insertRun("r-1", p.ID, "T-1", "claude", StateReview, day.Add(-time.Hour), 1, 0)
	f.insertRun("r-3", p.ID, "T-3", "claude", StateReview, day.Add(-time.Hour), 1, 0)

	// T-1 really waits: the project is held, and the status says why.
	if got, _ := Eligible(f.db, f.cfg, day); len(got) != 0 {
		t.Fatalf("eligible while held = %v", candidateIDs(got))
	}
	st, err := GetStatus(f.db, f.cfg, day)
	if err != nil {
		t.Fatal(err)
	}
	if st.Reason != "project held: alpha (1 unreviewed)" {
		t.Fatalf("status reason = %q", st.Reason)
	}

	// The owner merges T-1 by hand (moves it to Done): the project is free again.
	if err := backlog.OpenStore(p.Path).Update(func(doc *backlog.Document) error { return doc.Move("T-1", backlog.Done) }); err != nil {
		t.Fatal(err)
	}
	if got, _ := Eligible(f.db, f.cfg, day); !slices.Equal(candidateIDs(got), []string{"alpha/T-2"}) {
		t.Fatalf("eligible after hand move = %v", candidateIDs(got))
	}
	d := f.dispatcher(commitRunner(t), true)
	started, err := d.Tick(context.Background())
	d.Wait()
	if err != nil || len(started) != 1 || started[0].ItemID != "T-2" {
		t.Fatalf("tick started %+v (%v)", started, err)
	}
	for _, tc := range []struct{ id, state, reason string }{
		{"r-1", StateMerged, "moved by hand to Done"},
		{"r-3", StateDiscarded, "moved by hand to Blocked"},
	} {
		r, err := getRunByID(f.db, tc.id)
		if err != nil || r.State != tc.state || r.Reason != tc.reason || r.Ended.IsZero() {
			t.Errorf("run %s = %+v (%v), want %s %q", tc.id, r, err, tc.state, tc.reason)
		}
	}
}

// TestBacklogConflictIsRetried (m2): a backlog write that loses a race
// (ErrConflict) is retried once; when it keeps failing, the owner gets a
// run_failed event instead of a silently stuck In progress item.
func TestBacklogConflictIsRetried(t *testing.T) {
	tests := []struct {
		name      string
		conflicts int32
		want      backlog.Status
		event     bool
	}{
		{"one conflict: retried", 1, backlog.Blocked, false},
		{"persistent conflict: reported", 2, backlog.InProgress, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent size:s"))
			var inject atomic.Int32
			orig := updateBacklog
			t.Cleanup(func() { updateBacklog = orig })
			updateBacklog = func(root string, fn func(*backlog.Document) error) error {
				if inject.Load() > 0 {
					inject.Add(-1)
					return backlog.ErrConflict
				}
				return orig(root, fn)
			}
			d := f.dispatcher(commitRunner(t), false)
			d.Cfg.Dispatch.FixRuns = 0 // the block right after the gate is what this tests
			d.Check = func(context.Context, string) (bool, string) {
				inject.Store(tc.conflicts) // the next backlog write (block) conflicts
				return false, "FAIL go test"
			}
			if _, err := d.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			d.Wait()
			if got := f.item(p, "T-1").Status; got != tc.want {
				t.Fatalf("item = %v, want %v", got, tc.want)
			}
			var n int
			if err := f.db.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = 'run_failed' AND text LIKE '%BACKLOG.md write failed%'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if (n == 1) != tc.event {
				t.Fatalf("backlog failure events = %d, want event %v", n, tc.event)
			}
		})
	}
}

// TestRecoverOrphansAndStalePids (m3): an orphaned agent (group leader) is
// left alone until its run's deadline, then its group is killed and the run
// failed with the cap charged; a pid that is alive but no group leader (a
// reused pid) does not keep a run running and is never signalled.
func TestRecoverOrphansAndStalePids(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, "# Backlog\n\n## In progress\n\n- [ ] T-1 Overdue @agent\n- [ ] T-2 Young @agent\n- [ ] T-3 Reused pid @agent\n")
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	overdue, young, reused := sleeper(t, true), sleeper(t, true), sleeper(t, false)
	// size m: deadline = 45 min agent + 30 min gates + 15 min slack.
	f.insertRun("r-overdue", p.ID, "T-1", "claude", StateRunning, day.Add(-91*time.Minute), 0, overdue.Process.Pid)
	f.insertRun("r-young", p.ID, "T-2", "claude", StateRunning, day.Add(-10*time.Minute), 0, young.Process.Pid)
	f.insertRun("r-reused", p.ID, "T-3", "claude", StateRunning, day.Add(-10*time.Minute), 0, reused.Process.Pid)
	if _, err := f.db.Exec(`UPDATE runs SET owner_pid = ?`, dead.Process.Pid); err != nil {
		t.Fatal(err)
	}
	n, err := Recover(f.db, f.cfg, day)
	if err != nil || n != 2 {
		t.Fatalf("recover = %d %v, want 2", n, err)
	}
	waitExit(t, overdue, true)
	waitExit(t, young, false)
	waitExit(t, reused, false)
	for _, tc := range []struct {
		id, item, state string
		status          backlog.Status
	}{
		{"r-overdue", "T-1", StateFailed, backlog.Blocked}, // hung past its deadline: blocked, never requeued
		{"r-young", "T-2", StateRunning, backlog.InProgress},
		{"r-reused", "T-3", StateFailed, backlog.Ready}, // its process is gone: a restart's victim, requeued once
	} {
		r, _ := getRunByID(f.db, tc.id)
		if r.State != tc.state || f.item(p, tc.item).Status != tc.status {
			t.Errorf("%s: run %s item %v, want %s %v", tc.id, r.State, f.item(p, tc.item).Status, tc.state, tc.status)
		}
		if tc.state == StateFailed && (r.Reason != ReasonInterrupted || r.USD != 8) {
			t.Errorf("%s: reason %q usd %v, want %q and the $8 cap", tc.id, r.Reason, r.USD, ReasonInterrupted)
		}
	}
}

// waitExit asserts whether the sleeper exits within a few seconds.
func waitExit(t *testing.T, cmd *exec.Cmd, want bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	if !want {
		deadline = time.Now().Add(300 * time.Millisecond)
	}
	for time.Now().Before(deadline) {
		if !processAlive(cmd.Process.Pid) { // sleeper reaps its child
			if !want {
				t.Fatalf("pid %d was killed", cmd.Process.Pid)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if want {
		t.Fatalf("pid %d still runs", cmd.Process.Pid)
	}
}

// TestDefaultCheckHasPushGuard (m4): the gates run agent-editable commands;
// they must get the same push guard as the agent.
func TestDefaultCheckHasPushGuard(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD())
	envFile := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(filepath.Join(p.Path, ".baton.toml"), []byte("[check]\nfull = [[\"sh\", \"-c\", \"env > '"+envFile+"'\"]]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	passed, report := DefaultCheck(f.db, f.cfg)(context.Background(), p.Path)
	b, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("check did not run (passed %v): %v\n%s", passed, err, report)
	}
	env := strings.Split(strings.TrimSpace(string(b)), "\n")
	for _, want := range []string{"GIT_CONFIG_KEY_0=remote.origin.pushurl", "GIT_CONFIG_VALUE_0=disabled://", "GIT_CONFIG_COUNT=1"} {
		if !slices.Contains(env, want) {
			t.Errorf("check env lacks %s:\n%s", want, b)
		}
	}
}

// TestRerunAfterFailureReusesBranch (m5): a failed run keeps its branch and
// worktree; the next run of the item continues there instead of leaking a
// new -2 branch and worktree.
func TestRerunAfterFailureReusesBranch(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent size:s"))
	r := commitRunner(t)
	failing := f.dispatcher(r, false)
	if _, err := failing.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	failing.Wait()
	first, _ := GetRun(f.db, p.ID, "T-1")
	if first.State != StateFailed || f.item(p, "T-1").Status != backlog.Blocked {
		t.Fatalf("first run = %+v", first)
	}
	if _, err := os.Stat(first.Worktree); err != nil {
		t.Fatalf("failed run's worktree gone: %v", err)
	}
	if err := backlog.OpenStore(p.Path).Update(func(doc *backlog.Document) error { return doc.Move("T-1", backlog.Ready) }); err != nil {
		t.Fatal(err)
	}
	d := f.dispatcher(r, true)
	started, err := d.Tick(context.Background())
	d.Wait()
	if err != nil || len(started) != 1 {
		t.Fatalf("rerun started %+v (%v)", started, err)
	}
	second := started[0]
	if second.Branch != first.Branch || second.Worktree != first.Worktree {
		t.Fatalf("rerun on %s %s, first on %s %s", second.Branch, second.Worktree, first.Branch, first.Worktree)
	}
	if out := git(t, p.Path, "branch", "--list", "baton/*"); strings.Count(out, "baton/") != 1 {
		t.Fatalf("branches = %q", out)
	}
	if run, _ := GetRun(f.db, p.ID, "T-1"); run.State != StateReview || f.item(p, "T-1").Status != backlog.InReview {
		t.Fatalf("rerun = %+v", run)
	}
}

func TestCandidateModelRouting(t *testing.T) {
	cfg := config.Default()
	small, large := cfg.Models.DispatchSmall, cfg.Models.DispatchLarge
	for _, tc := range []struct {
		name string
		it   backlog.Item
		want string
	}{
		{"no size runs as m on the small model", backlog.Item{ID: "T-1"}, small},
		{"s", backlog.Item{ID: "T-1", Size: "s"}, small},
		{"m", backlog.Item{ID: "T-1", Size: "m"}, small},
		{"l", backlog.Item{ID: "T-1", Size: "l"}, large},
		{"security tag", backlog.Item{ID: "T-1", Size: "s", Tags: []string{"security"}}, large},
		{"design tag", backlog.Item{ID: "T-1", Tags: []string{"design"}}, large},
		{"other tags", backlog.Item{ID: "T-1", Tags: []string{"tooling", "docs"}}, small},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := candidate(cfg, projects.Project{ID: "p", Name: "p"}, tc.it)
			if c.Model != tc.want || c.Tool != ToolClaude {
				t.Fatalf("model = %s/%s, want claude/%s", c.Tool, c.Model, tc.want)
			}
			if tc.it.Size == "" && c.Size != "m" {
				t.Fatalf("size = %q, want m", c.Size)
			}
		})
	}
}
