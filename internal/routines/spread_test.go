package routines

import (
	"errors"
	"strings"
	"testing"
)

func TestSpreadTimeIsStableAndInTheWindow(t *testing.T) {
	seen := map[string]bool{}
	for _, id := range []string{"a", "b", "c", "d", "e", "0123456789", "d53a529f55"} {
		got := SpreadTime(id)
		if got != SpreadTime(id) {
			t.Fatalf("SpreadTime(%q) is not stable", id)
		}
		h, err := parseHM(got)
		if err != nil || h.minutes() < spreadFrom || h.minutes() >= spreadFrom+spreadSlots*spreadStep || h.m%spreadStep != 0 {
			t.Errorf("SpreadTime(%q) = %q, outside the window", id, got)
		}
		seen[got] = true
	}
	if len(seen) < 3 {
		t.Errorf("seven projects share %d times: not spread", len(seen))
	}
}

// A plan routine created without a time gets a spread time no other plan routine uses.
func TestCreatePlanWithoutTimeGetsAFreeSpreadTime(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", "private")
	in := f.plan(p)
	in.Schedule = Schedule{Kind: Daily}
	a := f.create(in)
	in.Name = "Second"
	b := f.create(in)
	if a.Schedule.Time == "" || b.Schedule.Time == "" || a.Schedule.Time == b.Schedule.Time {
		t.Fatalf("times %q and %q: want two different spread times", a.Schedule.Time, b.Schedule.Time)
	}
	if a.Schedule.Time != SpreadTime(p.ID) {
		t.Errorf("first time %q, want the project's spread time %q", a.Schedule.Time, SpreadTime(p.ID))
	}
	if a.NextRun.IsZero() {
		t.Error("no next run")
	}
	// a report routine still needs a time
	rep := f.report(p)
	rep.Schedule.Time = ""
	if _, err := f.svc.Create("m", rep); !errors.Is(err, ErrInvalid) {
		t.Errorf("a report without a time: %v", err)
	}
}

// Spread moves every plan routine but the first off a shared time, to distinct free times; report
// and hourly routines and the digest stay. Applying needs the preview's digest.
func TestSpreadPreviewAndApply(t *testing.T) {
	f := newFixture(t)
	var ids []int64
	for _, name := range []string{"alpha", "beta", "gamma"} {
		p := f.repo(name, "private")
		in := f.plan(p)
		in.Schedule = Schedule{Kind: Daily, Time: "08:00"}
		ids = append(ids, f.create(in).ID)
	}
	p := f.repo("delta", "private")
	rep := f.report(p)
	rep.Schedule = Schedule{Kind: Daily, Time: "08:00"}
	repID := f.create(rep).ID
	hourly := f.create(f.plan(p)) // 06:15 hourly: never moved
	if err := f.svc.SeedBuiltins(true); err != nil {
		t.Fatal(err)
	}

	pv, err := f.svc.SpreadPreview()
	if err != nil {
		t.Fatal(err)
	}
	if len(pv.Changes) != 2 || pv.Digest == "" {
		t.Fatalf("preview = %+v, want 2 changes", pv)
	}
	moved := map[int64]string{}
	for _, c := range pv.Changes {
		if c.From != "08:00" || c.To == "08:00" || c.To == "" {
			t.Errorf("change = %+v", c)
		}
		moved[c.RoutineID] = c.To
	}
	if _, ok := moved[ids[0]]; ok {
		t.Error("the first routine at the time was moved")
	}
	if moved[ids[1]] == moved[ids[2]] {
		t.Errorf("two routines moved to the same time %q", moved[ids[1]])
	}

	if _, err := f.svc.SpreadApply("alex@example.invalid", "stale"); !errors.Is(err, ErrSpreadChanged) {
		t.Fatalf("a stale digest: %v", err)
	}
	n, err := f.svc.SpreadApply("alex@example.invalid", pv.Digest)
	if err != nil || n != 2 {
		t.Fatalf("apply = %d, %v", n, err)
	}
	for id, to := range moved {
		r, _ := f.svc.Get(id)
		if r.Schedule.Time != to || r.NextRun.IsZero() || r.NextRun.In(f.clock.Location()).Format("15:04") != to {
			t.Errorf("routine %d: time %q next %v, want %q", id, r.Schedule.Time, r.NextRun, to)
		}
	}
	for _, id := range []int64{ids[0], repID, hourly.ID} {
		if r, _ := f.svc.Get(id); id != hourly.ID && r.Schedule.Time != "08:00" {
			t.Errorf("routine %d moved to %q", id, r.Schedule.Time)
		}
	}
	if pv2, _ := f.svc.SpreadPreview(); len(pv2.Changes) != 0 {
		t.Errorf("a second preview still has changes: %+v", pv2.Changes)
	}
	var audited int
	_ = f.db.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = 'routine' AND text LIKE '%spread%'`).Scan(&audited)
	if audited == 0 {
		t.Error("no audit event")
	}
}

// A paused routine is re-timed but stays paused (no next run).
func TestSpreadKeepsPausedRoutinesPaused(t *testing.T) {
	f := newFixture(t)
	var last Routine
	for _, name := range []string{"alpha", "beta"} {
		in := f.plan(f.repo(name, "private"))
		in.Schedule = Schedule{Kind: Weekly, Weekday: 1, Time: "08:00"}
		last = f.create(in)
	}
	if _, err := f.svc.SetPaused("m", last.ID, true); err != nil {
		t.Fatal(err)
	}
	pv, _ := f.svc.SpreadPreview()
	if len(pv.Changes) != 1 || !strings.Contains(pv.Changes[0].Describe, "Mondays") {
		t.Fatalf("preview = %+v", pv.Changes)
	}
	if _, err := f.svc.SpreadApply("m", pv.Digest); err != nil {
		t.Fatal(err)
	}
	if r, _ := f.svc.Get(last.ID); !r.Paused || !r.NextRun.IsZero() || r.Schedule.Time == "08:00" {
		t.Errorf("paused routine = %+v", r)
	}
}

// Weekly planners on different days do not clash; one on a day a daily planner covers does.
func TestSpreadWeeklyPlannersOnDifferentDays(t *testing.T) {
	f := newFixture(t)
	mk := func(name string, sc Schedule) int64 {
		in := f.plan(f.repo(name, "private"))
		in.Schedule = sc
		return f.create(in).ID
	}
	mk("alpha", Schedule{Kind: Weekly, Weekday: 1, Time: "08:00"})
	mk("beta", Schedule{Kind: Weekly, Weekday: 3, Time: "08:00"})
	pv, err := f.svc.SpreadPreview()
	if err != nil || len(pv.Changes) != 0 {
		t.Fatalf("weekly on different days: %+v %v", pv, err)
	}
	daily := mk("gamma", Schedule{Kind: Daily, Time: "08:00"})
	pv, err = f.svc.SpreadPreview()
	if err != nil || len(pv.Changes) != 1 || pv.Changes[0].RoutineID != daily {
		t.Fatalf("a daily planner at the same time: %+v %v", pv, err)
	}
	// a new weekly planner without a time avoids the daily one's time, but may share a slot with a
	// weekly planner of another day
	in := f.plan(f.repo("delta", "private"))
	in.Schedule = Schedule{Kind: Weekly, Weekday: 5}
	if got := f.create(in).Schedule.Time; got == "08:00" {
		t.Fatalf("new weekly planner got the daily planner's time %s", got)
	}
}
