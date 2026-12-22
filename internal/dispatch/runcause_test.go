package dispatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/projects"
)

// A task run the owner stops says so, whatever error the killed agent left, and is neither retried,
// requeued nor counted by the breaker; a routine run keeps ReasonInterrupted (the autopilot reads it).
func TestStopAllNamesTheOwner(t *testing.T) {
	for name, agentErr := range map[string]error{"cancelled": context.Canceled, "looks transient": errors.New("claude exited with 1: connection reset by peer")} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Small job @agent size:s"))
			started := make(chan struct{}, 2)
			d := f.dispatcher(&fakeRunner{fn: func(ctx context.Context, _ RunSpec) RunResult {
				started <- struct{}{}
				<-ctx.Done()
				return RunResult{Err: agentErr}
			}}, true)
			d.Cfg.Dispatch.Concurrency, d.Cfg.Dispatch.PerProject = 3, 3
			if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
				t.Fatal(err)
			}
			routine := make(chan RoutineResult, 1)
			go func() {
				res, _ := d.RunRoutine(context.Background(), routineJob(p))
				routine <- res
			}()
			<-started
			<-started
			if n, err := d.StopAll(context.Background()); err != nil || n != 2 {
				t.Fatalf("StopAll = %d %v", n, err)
			}
			d.Wait()
			run, err := GetRun(f.db, p.ID, "T-1")
			if err != nil || run.State != StateFailed || run.Reason != ReasonStopped || run.Cause != CauseStopped {
				t.Fatalf("run = %s %q %q %v", run.State, run.Reason, run.Cause, err)
			}
			if it := f.item(p, "T-1"); it.Status != backlog.Blocked {
				t.Fatalf("item %v", it.Status)
			}
			if n, _ := consecutiveFailures(f.db, p.ID); n != 0 {
				t.Fatalf("the breaker counted a stop: %d", n)
			}
			if res := <-routine; res.Run.Reason == ReasonStopped || res.Run.Cause != "" {
				t.Fatalf("routine = %q %q", res.Run.Reason, res.Run.Cause)
			}
		})
	}
}

// Baton died between the owner's stop and the run's end: recovery keeps his stop, it does not requeue.
func TestRecoverKeepsTheOwnersStop(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Small job @agent size:s"))
	if _, err := setItem(f.db, p, "T-1", backlog.InProgress, nil, nil); err != nil {
		t.Fatal(err)
	}
	f.insertRun("r-dead", p.ID, "T-1", "claude", StateRunning, day.Add(-10*time.Minute), 1, 0)
	if _, err := f.db.Exec(`UPDATE runs SET cause = ? WHERE id = 'r-dead'`, CauseStopped); err != nil {
		t.Fatal(err)
	}
	if n, err := Recover(f.db, f.cfg, day); err != nil || n != 1 {
		t.Fatalf("recover = %d %v", n, err)
	}
	run, _ := getRunByID(f.db, "r-dead")
	if run.Reason != ReasonStopped || run.Cause != CauseStopped || f.item(p, "T-1").Status != backlog.Blocked {
		t.Fatalf("run = %q %q, item %v", run.Reason, run.Cause, f.item(p, "T-1").Status)
	}
}

// The owner's stop may land after finish looked for it, while the failure is being classified: whichever
// way the run was about to end, it ends stopped, its item is blocked and the breaker counts nothing.
func TestAStopHoldsWhileTheRunIsEnding(t *testing.T) {
	outage := RunResult{Err: errors.New("API Error: 503 service unavailable")}
	for name, end := range map[string]func(d *Dispatcher, r live){
		"requeued after an outage": func(d *Dispatcher, r live) { d.requeueInfra(r, outage, "agent error: 503", TransientAPI) },
		"requeued after a restart": func(d *Dispatcher, r live) { d.requeueInterrupted(r, ReasonInterrupted) },
		"retried at once":          func(d *Dispatcher, r live) { d.retryNowWith(r, outage, "agent error: 503", retryPlan{}) },
		"blocked":                  func(d *Dispatcher, r live) { d.block(r, "gates failed") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Small job @agent size:s"))
			d := f.dispatcher(&fakeRunner{fn: func(context.Context, RunSpec) RunResult {
				t.Error("a stopped run was started again")
				return RunResult{}
			}}, true)
			if _, err := setItem(f.db, p, "T-1", backlog.InProgress, nil, nil); err != nil {
				t.Fatal(err)
			}
			f.insertRun("r-1", p.ID, "T-1", "claude", StateRunning, day, 1, 0)
			if _, err := f.db.Exec(`UPDATE runs SET cause = ? WHERE id = 'r-1'`, CauseStopped); err != nil {
				t.Fatal(err)
			}
			run, err := getRunByID(f.db, "r-1")
			if err != nil {
				t.Fatal(err)
			}
			end(d, live{Run: run, proj: p, root: p.Path, ctx: context.Background(), logDir: t.TempDir()})
			d.Wait()
			run, _ = getRunByID(f.db, "r-1")
			if run.State != StateFailed || run.Reason != ReasonStopped || run.Cause != CauseStopped || f.item(p, "T-1").Status != backlog.Blocked {
				t.Fatalf("run = %s %q %q, item %v", run.State, run.Reason, run.Cause, f.item(p, "T-1").Status)
			}
			if n, _ := consecutiveFailures(f.db, p.ID); n != 0 {
				t.Fatalf("the breaker counted a stop: %d", n)
			}
		})
	}
}
