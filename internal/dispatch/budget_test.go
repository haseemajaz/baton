package dispatch

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/projects"
	"baton/internal/spending"
)

func candidateOf(t *testing.T, d *Dispatcher, p projects.Project) Candidate {
	t.Helper()
	cs, err := Eligible(d.DB, d.Cfg, d.now())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.ProjectID == p.ID {
			return c
		}
	}
	t.Fatalf("no candidate in %s", p.Name)
	return Candidate{}
}

// A spend query that fails must stop the start (fail closed), not read as $0 spent.
func TestBudgetFailsClosedOnQueryError(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	d := f.dispatcher(commitRunner(t), true)
	c := candidateOf(t, d, p)
	if why := d.budgetBlocks(c, day); why != "" {
		t.Fatalf("healthy budget blocks: %q", why)
	}
	// The runs table cannot be read (a locked or damaged database): rename it away.
	if _, err := f.db.Exec(`ALTER TABLE runs RENAME TO runs_gone`); err != nil {
		t.Fatal(err)
	}
	why := d.budgetBlocks(c, day)
	if !strings.HasPrefix(why, ReasonBudgetUnavailable) {
		t.Fatalf("reason = %q, want %q", why, ReasonBudgetUnavailable)
	}
	if _, err := d.Tick(context.Background()); err == nil {
		t.Fatal("a tick over an unreadable database must fail, not start runs")
	}
	if _, _, err := SpentTodayErr(f.db, day); err == nil {
		t.Fatal("SpentTodayErr hides the query error")
	}
}

func TestStatusReportsUnreadableBudget(t *testing.T) {
	f := newFixture(t)
	f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	d := f.dispatcher(commitRunner(t), true)
	if _, err := f.db.Exec(`ALTER TABLE runs RENAME TO runs_gone`); err != nil {
		t.Fatal(err)
	}
	st, _ := getStatus(f.db, f.cfg, day, nil, nil)
	_ = d
	if st.BudgetError == "" {
		t.Fatalf("status = %+v", st)
	}
}

// One project may spend its daily budget (the default, or the owner's override) and no more; other
// projects keep their own.
func TestProjectDailyCap(t *testing.T) {
	f := newFixture(t)
	f.cfg.Dispatch.ProjectDailyUSD = 20
	a := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	b := f.repo("beta", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	f.insertRun("r-a", a.ID, "T-0", "claude", "merged", day.Add(-time.Hour), 18, 0)
	f.insertRun("r-b", b.ID, "T-0", "claude", "merged", day.Add(-time.Hour), 5, 0)
	d := f.dispatcher(commitRunner(t), true)
	if why := d.budgetBlocks(candidateOf(t, d, a), day); !strings.HasPrefix(why, ReasonProjectBudget) || !strings.Contains(why, "$18.00 of $20.00") {
		t.Fatalf("alpha: %q (18 spent + the $3 cap of a size s run is over $20)", why)
	}
	if why := d.budgetBlocks(candidateOf(t, d, b), day); why != "" {
		t.Fatalf("beta: %q", why)
	}
	lim := limits(50, 300, 6)
	lim.ProjectDailyUSD, lim.ProjectUSD = 20, map[string]float64{a.ID: 30}
	if err := spending.SetOverride(f.db, lim); err != nil {
		t.Fatal(err)
	}
	if why := d.budgetBlocks(candidateOf(t, d, a), day); why != "" {
		t.Fatalf("alpha with its own $30 cap: %q", why)
	}
	// What a running run may still spend counts against the project's day too.
	f.insertRun("r-run", a.ID, "T-9", "claude", StateRunning, day, 0, 0)
	if _, err := f.db.Exec(`UPDATE runs SET cap_usd = 10 WHERE id = 'r-run'`); err != nil {
		t.Fatal(err)
	}
	if why := d.budgetBlocks(candidateOf(t, d, a), day); !strings.HasPrefix(why, ReasonProjectBudget) {
		t.Fatalf("alpha with a run in flight: %q", why)
	}
}

// The monthly budget is on by default ($300) and counts months in the budget zone.
func TestDefaultMonthlyBudget(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	monthStart := time.Date(day.Year(), day.Month(), 1, 9, 0, 0, 0, time.Local)
	f.insertRun("r-1", p.ID, "T-0", "claude", "merged", monthStart, 298, 0)
	d := f.dispatcher(commitRunner(t), true)
	d.Now = func() time.Time { return monthStart.AddDate(0, 0, 3) }
	st, _ := d.Status(d.now())
	if st.MonthBudgetUSD != 300 {
		t.Fatalf("default monthly budget = %v", st.MonthBudgetUSD)
	}
	if why := d.budgetBlocks(candidateOf(t, d, p), d.now()); why != ReasonMonthly {
		t.Fatalf("298 spent + a $3 cap is over $300: %q", why)
	}
}

// Days start at midnight in the budget zone, not in the process's zone.
func TestBudgetDayBoundaryInBudgetZone(t *testing.T) {
	f := newFixture(t)
	f.cfg.Dispatch.TimeZone = "Pacific/Auckland" // UTC+13 in December
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	spent := time.Date(2026, 12, 18, 10, 30, 0, 0, time.UTC) // 23:30 on the 18th in Auckland
	now := time.Date(2026, 12, 18, 11, 30, 0, 0, time.UTC)   // 00:30 on the 19th there
	f.insertRun("r-1", p.ID, "T-0", "claude", "merged", spent, 49, 0)
	d := f.dispatcher(commitRunner(t), true)
	d.Now = func() time.Time { return now }
	c := candidateOf(t, d, p)
	if why := d.budgetBlocks(c, now); why != "" {
		t.Fatalf("yesterday's spend (in the budget zone) must not count: %q", why)
	}
	var gotDay string
	d.External = func(day string) (float64, int) { gotDay = day; return 0, 0 }
	d.budgetBlocks(c, now)
	if gotDay != "2026-12-19" {
		t.Fatalf("the pool day is the budget zone's: %q", gotDay)
	}
	f.cfg.Dispatch.TimeZone = "UTC"
	d.Cfg = f.cfg
	if why := d.budgetBlocks(c, now); why != ReasonBudget {
		t.Fatalf("in UTC the same spend is today's: %q", why)
	}
}

// Alerts at 50, 80 and 100 percent of the daily and the monthly budget, once per day or month; and
// once when the budget halts a start.
func TestBudgetAlertsOncePerThresholdAndPeriod(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	d := f.dispatcher(commitRunner(t), true)
	var sent []string
	d.Notify = func(title, body string) error { sent = append(sent, title+"|"+body); return nil }
	spend := func(id string, usd float64) {
		f.insertRun(id, p.ID, "T-0", "claude", "merged", day.Add(-time.Hour), usd, 0)
	}
	d.watchBudget(day)
	if len(sent) != 0 {
		t.Fatalf("no spend, no alert: %v", sent)
	}
	spend("r-1", 26) // 52% of $50
	d.watchBudget(day)
	d.watchBudget(day)
	if len(sent) != 1 || !strings.Contains(sent[0], "50%") || !strings.Contains(sent[0], "Daily budget") {
		t.Fatalf("50%%: %v", sent)
	}
	spend("r-2", 15) // 82%
	d.watchBudget(day)
	spend("r-3", 10) // 102%: 100 only (the 80 was sent)
	d.watchBudget(day)
	d.watchBudget(day)
	if len(sent) != 3 || !strings.Contains(sent[1], "80%") || !strings.Contains(sent[2], "100%") {
		t.Fatalf("80 and 100: %v", sent)
	}
	// 51 of 300 is not yet a monthly threshold; 160 is over 50%.
	spend("r-4", 110) // month 161 = 54%
	d.watchBudget(day)
	if len(sent) != 4 || !strings.Contains(sent[3], "Monthly budget 50%") {
		t.Fatalf("monthly: %v", sent)
	}
	// The next day alerts again; the month's 50% does not repeat.
	next := day.AddDate(0, 0, 1)
	d.watchBudget(next)
	if len(sent) != 4 {
		t.Fatalf("a new day with no spend: %v", sent)
	}
	f.insertRun("r-5", p.ID, "T-0", "claude", "merged", next.Add(-time.Hour), 30, 0)
	d.watchBudget(next)
	if len(sent) != 5 || !strings.Contains(sent[4], "Daily budget 50%") {
		t.Fatalf("next day: %v", sent)
	}
}

func TestBudgetHaltAlertOnce(t *testing.T) {
	f := newFixture(t)
	f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	d := f.dispatcher(commitRunner(t), true)
	var sent []string
	d.Notify = func(title, body string) error { sent = append(sent, title+"|"+body); return nil }
	p := f.proj["alpha"]
	f.insertRun("r-1", p.ID, "T-0", "claude", "merged", day.Add(-time.Hour), 49, 0)
	for i := 0; i < 3; i++ {
		if got := tickWait(t, d); len(got) != 0 {
			t.Fatal("over budget: nothing starts")
		}
	}
	halts := 0
	for _, s := range sent {
		if strings.HasPrefix(s, "Baton stopped starting agents|") && strings.Contains(s, "daily budget is used up") {
			halts++
		}
	}
	if halts != 1 {
		t.Fatalf("one halt alert, got %d in %v", halts, sent)
	}
}

// T-64: an alert whose send failed is not lost; it is sent again after a wait, once.
func TestBudgetAlertSurvivesAFailedSend(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	d := f.dispatcher(commitRunner(t), true)
	down, tries := true, 0
	var sent []string
	d.Notify = func(title, body string) error {
		tries++
		if down {
			return errors.New("telegram: timeout")
		}
		sent = append(sent, title)
		return nil
	}
	f.insertRun("r-1", p.ID, "T-0", "claude", "merged", day.Add(-time.Hour), 49, 0) // 98% of $50
	c := Candidate{ProjectID: p.ID, Project: "alpha"}
	d.watchBudget(day)
	d.watchBudget(day.Add(30 * time.Second))
	d.noteHalt(c, ReasonBudget, day.Add(30*time.Second))
	if tries != 1 {
		t.Fatalf("a failed send holds the dispatcher once per wait, tried %d times", tries)
	}
	down = false
	later := day.Add(notifyRetryEvery)
	for range 2 {
		d.watchBudget(later)
		d.noteHalt(c, ReasonBudget, later)
	}
	if want := []string{"Baton budget 50%", "Baton budget 80%", "Baton stopped starting agents"}; !slices.Equal(sent, want) {
		t.Fatalf("sent %v, want %v", sent, want)
	}
}
