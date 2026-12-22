package routines

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"

	"baton/internal/dispatch"
)

// Run now with no free agent slot: a skipped row with the reason, and an error that says so.
func TestRunNowWithoutASlotIsSkippedAndSaysSo(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	f.run.refuse = func(dispatch.RoutineJob) error { return dispatch.ErrBusy }
	err := f.svc.RunNow(context.Background(), "alex@example.invalid", r.ID)
	if !errors.Is(err, ErrSkipped) || !strings.Contains(err.Error(), "no free agent slot") {
		t.Fatalf("RunNow = %v, want ErrSkipped naming the slot", err)
	}
	f.svc.Wait()
	runs := f.runsOf(r.ID)
	if len(runs) != 1 || runs[0].State != RunSkipped || runs[0].Reason != "no free agent slot" || runs[0].Origin != OriginManual {
		t.Fatalf("runs = %+v", runs)
	}
	// The routine is free again and runs once a slot is free.
	f.run.refuse = nil
	if err := f.svc.RunNow(context.Background(), "alex@example.invalid", r.ID); err != nil {
		t.Fatalf("second RunNow = %v", err)
	}
	f.svc.Wait()
	if runs := f.runsOf(r.ID); runs[0].State != RunDone {
		t.Errorf("runs = %+v", runs)
	}
}

// A refusal by the dispatcher (off, paused, budget) is also reported by Run now, with its reason.
func TestRunNowRefusedByTheDispatcherSaysWhy(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	f.run.refuse = func(dispatch.RoutineJob) error { return wrapNotNow("the daily budget is spent") }
	err := f.svc.RunNow(context.Background(), "alex@example.invalid", r.ID)
	if !errors.Is(err, ErrSkipped) || !strings.Contains(err.Error(), "the daily budget is spent") {
		t.Fatalf("RunNow = %v", err)
	}
}

// The scheduled firing that found no slot puts the schedule back only after the routine is no longer
// marked running, so the next tick fires it instead of recording "still running".
func TestDeferralDoesNotRaceTheRunningMark(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.plan(p))
	f.at(10, 15)
	var mu sync.Mutex
	busy := true
	f.run.refuse = func(dispatch.RoutineJob) error {
		mu.Lock()
		defer mu.Unlock()
		if busy {
			return dispatch.ErrBusy
		}
		return nil
	}
	for range 5 {
		f.tick()
		got, _ := f.svc.Get(r.ID)
		if got.NextRun.After(*f.clock) {
			t.Fatalf("next run %v moved on although nothing ran", got.NextRun)
		}
		f.svc.mu.Lock()
		marked := f.svc.running[r.ID]
		f.svc.mu.Unlock()
		if marked {
			t.Fatal("the routine is still marked running after its deferral")
		}
	}
	if n := len(f.runsOf(r.ID)); n != 0 {
		t.Errorf("%d rows: a deferred firing must leave none (no spurious skipped rows)", n)
	}
	mu.Lock()
	busy = false
	mu.Unlock()
	f.run.fn = planAnswer()
	f.tick()
	if runs := f.runsOf(r.ID); len(runs) != 1 || runs[0].State != RunDone {
		t.Errorf("runs = %+v", runs)
	}
}

// A skipped firing does not end a failure streak: fail, skip, fail is one outage and pages once.
func TestSkippedFiringDoesNotRepageAFailure(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	r := f.create(f.report(p))
	fail := func(dispatch.RoutineJob) (dispatch.RoutineResult, error) {
		return dispatch.RoutineResult{}, errors.New("boom")
	}
	f.run.fn = fail
	fire(t, f, r)
	id, err := startRun(f.db, r.ID, OriginSchedule, *f.clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := endRun(f.db, id, Run{State: RunSkipped, Reason: noSlot}, *f.clock); err != nil {
		t.Fatal(err)
	}
	if got := lastRunState(f.db, r.ID); got != RunFailed {
		t.Fatalf("lastRunState = %q, want failed (the skip is ignored)", got)
	}
	fire(t, f, r)
	if msgs := f.sent.all(); len(msgs) != 1 {
		t.Errorf("messages = %v, want the failure once", msgs)
	}
}

// What leaves Baton does not carry the word Yonder, even from a routine's own name or a failure reason.
func TestYonderInNameOrReasonIsNotSent(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	in := f.report(p)
	in.Name = "Yonder pricing watch"
	r := f.create(in)
	f.run.fn = func(dispatch.RoutineJob) (dispatch.RoutineResult, error) {
		return dispatch.RoutineResult{}, errors.New("cannot reach the Yonder API")
	}
	fire(t, f, r)
	f.run.fn = nil
	fire(t, f, r)
	msgs := f.sent.all()
	if len(msgs) != 2 {
		t.Fatalf("messages = %v", msgs)
	}
	for _, m := range msgs {
		if strings.Contains(strings.ToLower(m), "yonder") {
			t.Errorf("message names Yonder: %q", m)
		}
	}
	if !strings.Contains(msgs[0], "failed, see the browser") {
		t.Errorf("failure message = %q", msgs[0])
	}
}

// The day cap must leave room for one run: it is checked against the run cap, or the size's cap
// when the run cap is 0.
func TestDayCapMustCoverOneRun(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	sizeCap := dispatch.Limits(f.db, f.cfg).Cap("m")
	in := f.report(p) // size m, run cap 0 = the size's cap
	in.CapDayUSD = sizeCap / 2
	if _, err := f.svc.Create("x", in); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "per-day cap") {
		t.Errorf("a day cap below the size's cap: %v", err)
	}
	in.CapDayUSD = sizeCap
	r, err := f.svc.Create("x", in)
	if err != nil {
		t.Fatalf("a day cap equal to the size's cap: %v", err)
	}
	in.CapRunUSD, in.CapDayUSD = 4, 2 // already refused by Validate; the update path too
	if _, err := f.svc.Update("x", r.ID, in); !errors.Is(err, ErrInvalid) {
		t.Errorf("update: %v", err)
	}
	in.CapRunUSD, in.CapDayUSD = 0, sizeCap/2
	if _, err := f.svc.Update("x", r.ID, in); !errors.Is(err, ErrInvalid) {
		t.Errorf("update below the size's cap: %v", err)
	}
}

// The day's spend is read from the dispatcher's runs, so a run that was recovered or never closed
// its firing still counts.
func TestDayCapReadsTheRunsTable(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	in := f.report(p)
	in.CapRunUSD, in.CapDayUSD = 1, 2
	r := f.create(in)
	f.insertRun("r-old", p.ID, dispatch.RoutineItemPrefix+strconv.FormatInt(r.ID, 10), dispatch.StateFailed, *f.clock, 1.5) // a firing record that was lost
	err := f.svc.RunNow(context.Background(), "x", r.ID)
	if !errors.Is(err, ErrSkipped) || !strings.Contains(err.Error(), "daily cap") {
		t.Fatalf("RunNow = %v, want the daily cap", err)
	}
}
