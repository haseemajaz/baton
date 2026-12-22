package dispatch

import (
	"context"
	"strings"
	"testing"
	"time"

	"baton/internal/planlimits"
	"baton/internal/projects"
	"baton/internal/spending"
)

func limits(daily, monthly float64, codex int) spending.Limits {
	return spending.Limits{DailyUSD: daily, CapUSD: map[string]float64{"s": 3, "m": 8, "l": 15}, CodexRunsPerDay: codex, MonthlyUSD: monthly}
}

// The dispatcher applies the owner's override at once, in both directions.
func TestSpendingOverrideTakesEffect(t *testing.T) {
	tests := []struct {
		name      string
		spent     float64
		override  *spending.Limits
		wantStart bool
		wantLimit float64
	}{
		{"config default allows", 30, nil, true, 50},
		{"lower daily budget blocks", 30, ptr(limits(32, 0, 6)), false, 32},
		{"higher daily budget allows", 48, ptr(limits(100, 0, 6)), true, 100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Small job @agent size:s"))
			f.insertRun("r-old", p.ID, "T-0", "claude", "merged", day.Add(-time.Hour), tt.spent, 0)
			if tt.override != nil {
				if err := spending.SetOverride(f.db, *tt.override); err != nil {
					t.Fatal(err)
				}
			}
			d := f.dispatcher(commitRunner(t), true)
			started, err := d.Tick(context.Background())
			d.Wait()
			if err != nil {
				t.Fatal(err)
			}
			if (len(started) == 1) != tt.wantStart {
				t.Fatalf("started %d, want start %v", len(started), tt.wantStart)
			}
			st, err := d.Status(day)
			if err != nil {
				t.Fatal(err)
			}
			if st.BudgetUSD != tt.wantLimit {
				t.Fatalf("budget = %v, want %v", st.BudgetUSD, tt.wantLimit)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

// The monthly budget stops new runs at 100%, with the other side's month.
func TestMonthlyBudgetHardStop(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Small job @agent size:s"))
	monthStart := time.Date(day.Year(), day.Month(), 1, 9, 0, 0, 0, time.Local)
	f.insertRun("r-early", p.ID, "T-0", "claude", "merged", monthStart, 500, 0)
	if err := spending.SetOverride(f.db, limits(50, 600, 6)); err != nil {
		t.Fatal(err)
	}
	d := f.dispatcher(commitRunner(t), true)
	var gotMonth string
	d.ExternalMonth = func(month, _ string) float64 { gotMonth = month; return 98 }
	started, err := d.Tick(context.Background())
	d.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if len(started) != 0 {
		t.Fatal("started a run past the monthly budget")
	}
	if gotMonth != day.Format("2006-01") {
		t.Fatalf("ExternalMonth month = %q", gotMonth)
	}
	st, err := d.Status(day)
	if err != nil {
		t.Fatal(err)
	}
	if st.Reason != ReasonMonthly || st.MonthSpentUSD != 598 || st.MonthBudgetUSD != 600 {
		t.Fatalf("status = %+v", st)
	}
	// Without the other side's 98 the run fits (500 + 3 <= 600).
	d.ExternalMonth = nil
	if started, err = d.Tick(context.Background()); err != nil || len(started) != 1 {
		t.Fatalf("started %d, %v", len(started), err)
	}
	d.Wait()
}

// A tool whose plan window is at 90% or more waits until its reset, in
// Tick, RunNow and the status.
func TestPlanLimitWait(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Small job @agent size:s"))
	reset := day.Add(90 * time.Minute)
	if err := planlimits.Record(f.db, planlimits.Reading{Tool: planlimits.ToolClaude, Source: "d-00000001", Via: planlimits.ViaStatusLine,
		At: day.Add(-time.Minute).Unix(), Windows: []planlimits.Window{{Name: planlimits.WindowFiveHour, UsedPct: 93, WindowMin: 300, ResetsAt: reset.Unix()}}}, day); err != nil {
		t.Fatal(err)
	}
	d := f.dispatcher(commitRunner(t), true)
	started, err := d.Tick(context.Background())
	if err != nil || len(started) != 0 {
		t.Fatalf("started %d, %v", len(started), err)
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err == nil || !strings.Contains(err.Error(), "waits for the plan limit") {
		t.Fatalf("RunNow = %v", err)
	}
	st, err := d.Status(day)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.PlanWaits) != 1 || st.PlanWaits[0].Tool != "claude" || !strings.Contains(st.Reason, "claude waits for the plan limit: 5-hour window at 93%") {
		t.Fatalf("status = %+v", st)
	}
	// Codex is not affected by Claude's window; after the reset Claude runs again.
	d.Now = func() time.Time { return reset.Add(time.Second) }
	started, err = d.Tick(context.Background())
	d.Wait()
	if err != nil || len(started) != 1 {
		t.Fatalf("after reset started %d, %v", len(started), err)
	}
}

// Codex runs per day come from the effective limits too.
func TestCodexRunsOverride(t *testing.T) {
	f := newFixture(t)
	f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Codex job #codex @agent size:s"))
	if err := spending.SetOverride(f.db, limits(50, 0, 0)); err != nil {
		t.Fatal(err)
	}
	d := f.dispatcher(commitRunner(t), true)
	started, err := d.Tick(context.Background())
	d.Wait()
	if err != nil || len(started) != 0 {
		t.Fatalf("started %d codex runs with a limit of 0, %v", len(started), err)
	}
}
