package telegram

import (
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/orchestrator"
	"baton/internal/settings"
	"baton/internal/spending"
)

// TestFactsKeepWorkOut: pseudonymised work projects, work-profile projects and titles that
// mention a restricted term never reach the model's prompt or a /status answer; only a count of work does.
func TestFactsKeepWorkOut(t *testing.T) {
	e := newEnv(t)
	e.project("alpha", "write the docs", "Yonder feed import", "third item")
	e.satMac("dev1", "mac-priv", "Macpriv", "private", true, "T-1", "mac private task")
	e.satMac("dev1", "mac-yonder", "Real Yonder Project", "yonder", true, "T-2", "secret yonder task title")
	e.satTotals("dev1", "yonder-12", "Secret Real Name")

	f, err := FactsSource{DB: e.db, Svc: e.svc, Cfg: e.svc.Cfg, Now: func() time.Time { return e.now }}.Build()
	if err != nil {
		t.Fatal(err)
	}
	prompt, short := f.Prompt(), f.Short(orchestrator.LangEN)
	for _, secret := range []string{"Secret Real Name", "yonder-12", "Real Yonder Project", "secret yonder task title", "Yonder feed import"} {
		if strings.Contains(prompt, secret) || strings.Contains(short, secret) {
			t.Fatalf("%q leaked:\n%s\n%s", secret, prompt, short)
		}
	}
	for _, want := range []string{"alpha: 3", "write the docs", "Macpriv", "Work projects (1): 1 open items, no details", "(hidden)"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	if !strings.Contains(short, "Mac: online") || len([]rune(short)) > 450 {
		t.Fatalf("short = %q", short)
	}

	// Through the model path: the prompt the fake model receives has no secret either.
	e.agent.answer(`{"reply":"alpha has 3 open items.","project_id":null,"new_project":null,"tasks":[],"start":false,"confidence":0.9,"alternatives":[]}`, 0.001)
	e.handle(msg(1, "how is alpha doing?"))
	got := e.agent.lastPrompt()
	for _, secret := range []string{"Secret Real Name", "yonder-12", "Real Yonder Project", "secret yonder task title", "Yonder feed import"} {
		if strings.Contains(got, secret) {
			t.Fatalf("%q reached the model", secret)
		}
	}
	if !strings.Contains(got, "Facts Baton knows now") || !strings.Contains(got, "alpha: 3") {
		t.Fatalf("facts block missing from the prompt")
	}
	if sent := e.api.sent(); len(sent) != 1 || !strings.Contains(sent[0], "3 open items") || len(e.api.of("sendMessage")[0].Body) > 3 {
		t.Fatalf("a status answer carries no buttons: %v %+v", sent, e.api.of("sendMessage")[0].Body)
	}
	// And /status answers without the model.
	n := e.agent.calls()
	e.handle(msg(2, "/status"))
	if e.agent.calls() != n {
		t.Fatal("/status called the model")
	}
	st := e.api.sent()[1]
	if !strings.Contains(st, "Open:") || strings.Contains(st, "Secret") {
		t.Fatalf("/status = %q", st)
	}
}

// TestFactsReportWork: review, blocked, decisions and spend show up.
func TestFactsReportWork(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	if err := backlog.OpenStore(p.Path).Update(func(d *backlog.Document) error {
		d.Add(backlog.Item{Kind: backlog.KindTask, Title: "under review", Status: backlog.InReview})
		d.Add(backlog.Item{Kind: backlog.KindTask, Title: "stuck", Status: backlog.Blocked})
		d.Add(backlog.Item{Kind: backlog.KindDecision, Title: "which db", Status: backlog.NeedsDecision})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f, err := FactsSource{DB: e.db, Svc: e.svc, Cfg: e.svc.Cfg, Now: func() time.Time { return e.now }}.Build()
	if err != nil {
		t.Fatal(err)
	}
	s := f.Short(orchestrator.LangEN)
	for _, want := range []string{"In review: 1 (alpha", "Blocked: 1 (alpha", "Decisions: 1 (alpha", "Mac: no Mac paired"} {
		if !strings.Contains(s, want) {
			t.Errorf("short lacks %q:\n%s", want, s)
		}
	}
}

// addRun stores a run row.
func (e *env) addRun(projectID, item, state string, started, ended time.Time, usd float64) {
	e.t.Helper()
	var end int64
	if !ended.IsZero() {
		end = ended.Unix()
	}
	if _, err := e.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, ended, usd)
		VALUES (?, ?, ?, 'claude', 'sonnet', 's', 'b', 'main', 'w', ?, ?, ?, ?)`,
		"r-"+projectID+"-"+item+"-"+state, projectID, item, state, started.Unix(), end, usd); err != nil {
		e.t.Fatal(err)
	}
}

// TestFactsLiveState is the regression for the answer "Z podkladů nedokážu poznat, jestli autopilot běží"
// (the live state was missing): the facts now carry what runs, what happened in 24 hours, the autopilot, the
// dispatcher, the breaker, the budget and the routines, with work only counted.
func TestFactsLiveState(t *testing.T) {
	e := newEnv(t)
	alpha := e.project("alpha")
	if err := backlog.OpenStore(alpha.Path).Update(func(d *backlog.Document) error {
		d.Add(backlog.Item{Kind: backlog.KindTask, Title: "write the parser", Status: backlog.InProgress})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	secret := e.project("secret-tool", "Yonder thing")
	if _, err := e.db.Exec(`UPDATE projects SET profile = 'yonder' WHERE id = ?`, secret.ID); err != nil {
		t.Fatal(err)
	}
	e.addRun(alpha.ID, "T-1", "running", e.now.Add(-12*time.Minute), time.Time{}, 0.4)
	e.addRun(secret.ID, "T-1", "running", e.now.Add(-5*time.Minute), time.Time{}, 0.1)
	e.addRun("p-gone", "T-9", "running", e.now.Add(-5*time.Minute), time.Time{}, 0) // a project Baton cannot place
	e.addRun(alpha.ID, "T-2", "merged", e.now.Add(-3*time.Hour), e.now.Add(-time.Hour), 0.2)
	e.addRun(alpha.ID, "T-3", "failed", e.now.Add(-3*time.Hour), e.now.Add(-2*time.Hour), 0.3)
	e.addRun(alpha.ID, "T-4", "review", e.now.Add(-3*time.Hour), e.now.Add(-2*time.Hour), 0.3)
	e.addRun(alpha.ID, "T-5", "merged", e.now.Add(-50*time.Hour), e.now.Add(-49*time.Hour), 0.2)
	if _, err := e.db.Exec(`INSERT INTO autopilot_reviews (project_id, item_id, run_id, outcome, merged, at) VALUES (?, 'T-2', 'r-x', 'merged', 1, ?)`,
		alpha.ID, e.now.Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO routines (name, kind, project_id, schedule, next_run, paused, created, updated)
		VALUES ('nightly plan', 'plan', ?, '{}', ?, 0, 1, 1), ('secret report', 'report', ?, '{}', 0, 1, 1, 1)`,
		alpha.ID, e.now.Add(8*time.Hour).Unix(), secret.ID); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(e.db, settings.KeyDispatchPaused, "true"); err != nil {
		t.Fatal(err)
	}

	f, err := FactsSource{DB: e.db, Svc: e.svc, Cfg: e.svc.Cfg, Now: func() time.Time { return e.now }}.Build()
	if err != nil {
		t.Fatal(err)
	}
	p := f.Prompt()
	for _, want := range []string{
		"Running now: alpha T-1 write the parser (12 min, $0.40)", "1 work run",
		"Last 24 h: 1 merged (1 by auto-merge), 1 failed; in review now: 1",
		"Autopilot: on", "Dispatcher: paused",
		"Agent runs: today $1.30", "this month $",
		"Routines: nightly plan (alpha, plan): next " + e.now.Add(8*time.Hour).In(spending.Location(e.db, e.svc.Cfg)).Format("15:04"),
	} {
		if !strings.Contains(p, want) {
			t.Errorf("facts lack %q:\n%s", want, p)
		}
	}
	for _, secretText := range []string{"secret-tool", "secret report", "Yonder thing"} {
		if strings.Contains(p, secretText) {
			t.Errorf("%q leaked:\n%s", secretText, p)
		}
	}
	if !strings.Contains(p, "1 work run(s), no details; plus 1 other run(s) of projects not offered here") {
		t.Errorf("an unknown project's run is not counted apart from work:\n%s", p)
	}
	if st := f.Short(orchestrator.LangEN); !strings.Contains(st, "Running: 3. Autopilot: on.") {
		t.Errorf("/status lacks the live line: %q", st)
	}
	if !strings.Contains(p, "1 routine(s) of work projects") {
		t.Errorf("work routine not counted:\n%s", p)
	}

	// The kill switch and the breaker show up too.
	if err := settings.Set(e.db, settings.KeyAutopilotOff, "true"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(e.db, "breaker_global", `{"tripped":true,"reason":"engine down"}`); err != nil {
		t.Fatal(err)
	}
	f, _ = FactsSource{DB: e.db, Svc: e.svc, Cfg: e.svc.Cfg, Now: func() time.Time { return e.now }}.Build()
	if p := f.Prompt(); !strings.Contains(p, "Autopilot: stopped (kill switch)") || !strings.Contains(p, "circuit breaker tripped") {
		t.Errorf("stopped state missing:\n%s", p)
	}
}
