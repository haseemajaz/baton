package orchestrator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/satellite"
	"baton/internal/schedule"
	"baton/internal/settings"
)

func scheduleBoard(t *testing.T, path string) {
	t.Helper()
	board := "# Backlog\n\n## Ready\n- [ ] T-5 nightly job @agent\n- [ ] T-6 risky #security @agent\n"
	if err := os.WriteFile(filepath.Join(path, "BACKLOG.md"), []byte(board), 0o600); err != nil {
		t.Fatal(err)
	}
}

func startNote(t *testing.T, path, id string) string {
	t.Helper()
	doc, err := backlog.OpenStore(path).Load()
	if err != nil {
		t.Fatal(err)
	}
	return doc.Find(id).Note(backlog.KeyStartAt)
}

func TestChatSchedulesARunWithoutTheModel(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	scheduleBoard(t, p.Path)
	a := e.ask("run T-5 at 02:00", "").Assistant
	if a.Source != SourceRules || a.Proposal != nil || startNote(t, p.Path, "T-5") == "" || !strings.Contains(a.Text, "02:00") {
		t.Fatalf("reply = %+v, note %q", a, startNote(t, p.Path, "T-5"))
	}
	if len(e.agent.models) != 0 || len(e.runs) != 0 {
		t.Fatal("scheduling called the model or started a run")
	}
	a = e.ask("run T-6 at 02:00", "").Assistant
	if startNote(t, p.Path, "T-6") != "" || !strings.Contains(a.Text, "#security") {
		t.Fatalf("a task that only starts on Run was scheduled: %q", a.Text)
	}
}

func TestChatAsksWhichProject(t *testing.T) {
	e := newEnv(t)
	a, b := e.project("opsctl"), e.project("garage")
	scheduleBoard(t, a.Path)
	scheduleBoard(t, b.Path)
	r := e.ask("run T-5 at 02:00", "").Assistant
	if startNote(t, a.Path, "T-5")+startNote(t, b.Path, "T-5") != "" || !strings.Contains(r.Text, "opsctl") {
		t.Fatalf("reply = %q", r.Text)
	}
	e.ask("garage: run T-5 at 02:00", "")
	if startNote(t, a.Path, "T-5") != "" || startNote(t, b.Path, "T-5") == "" {
		t.Fatal("the named project was not the one scheduled")
	}
}

// Telegram may delay a task, but never bring forward a start time set before.
func TestTelegramCannotAdvanceAStart(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	scheduleBoard(t, p.Path)
	ask := func(text string) string {
		x, err := e.s.ProposeIn(context.Background(), e.s.TelegramChannel(""), text, "")
		if err != nil {
			t.Fatal(err)
		}
		return x.Assistant.Text
	}
	ask("run T-5 in 5 days")
	before := startNote(t, p.Path, "T-5")
	ask("run T-5 in 1 hours")
	if before == "" || startNote(t, p.Path, "T-5") != before {
		t.Fatalf("start moved from %q to %q", before, startNote(t, p.Path, "T-5"))
	}
}

func TestChatReminder(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	scheduleBoard(t, p.Path)
	a := e.ask("remind me in 2 days to check T-5", "").Assistant
	rs, err := schedule.Pending(e.s.DB)
	if err != nil || len(rs) != 1 || rs[0].Text != "check T-5" || rs[0].Item != "T-5" || rs[0].Project != p.ID {
		t.Fatalf("pending = %+v, %v; reply %q", rs, err, a.Text)
	}
	if d := rs[0].Due.Sub(e.s.now()); d < 47*time.Hour || d > 49*time.Hour {
		t.Fatalf("due in %v", d)
	}
	if a := e.ask("remind me to water the plants", "").Assistant; !strings.Contains(a.Text, "When") {
		t.Fatalf("reply = %q", a.Text)
	}
	if rs, _ := schedule.Pending(e.s.DB); len(rs) != 1 || len(e.agent.models) != 0 {
		t.Fatal("a reminder without a time was stored or sent to the model")
	}
}

// /run does not override a start time: only the owner's Run in the browser does.
func TestTelegramRunRefusesAScheduledItem(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	e.s.Cfg.Dispatch.Enabled = true
	if err := settings.Set(e.s.DB, settings.KeyTelegramAutostart, "true"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES (?, ?, 0)`, p.ID, satellite.HomeServer); err != nil {
		t.Fatal(err)
	}
	for _, start := range []string{"2099-01-01 02:00", "not a time"} {
		board := "# Backlog\n\n## Ready\n- [ ] T-5 nightly job @agent\n  Start-at: " + start + "\n"
		if err := os.WriteFile(filepath.Join(p.Path, "BACKLOG.md"), []byte(board), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := e.s.RunFromTelegram(context.Background(), "opsctl", "T-5", "owner", LangEN)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "scheduled") || !strings.Contains(err.Error(), "browser") || strings.Contains(err.Error(), "not a time") || len(e.runs) != 0 {
			t.Fatalf("start %q: /run = %v, runs %v", start, err, e.runs)
		}
	}
}

// The "only later" check is made on the file being written, not on a copy read before.
func TestTelegramLaterCheckIsAtomic(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	scheduleBoard(t, p.Path)
	held, done := make(chan struct{}), make(chan error)
	go func() {
		done <- backlog.OpenStore(p.Path).Update(func(doc *backlog.Document) error {
			close(held)
			time.Sleep(500 * time.Millisecond) // the chat command arrives while the browser writes
			return doc.SetNote("T-5", backlog.KeyStartAt, "2099-01-01 02:00")
		})
	}()
	<-held
	x, err := e.s.ProposeIn(context.Background(), e.s.TelegramChannel(""), "run T-5 in 1 hours", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := startNote(t, p.Path, "T-5"); got != "2099-01-01 02:00" {
		t.Fatalf("start = %q, reply %q", got, x.Assistant.Text)
	}
}

func TestChatReminderNeedsAChannel(t *testing.T) {
	e := newEnv(t)
	e.s.CanRemind = func() bool { return false }
	a := e.ask("remind me Friday to renew", "").Assistant
	if rs, _ := schedule.Pending(e.s.DB); len(rs) != 0 || !strings.Contains(a.Text, "nothing can deliver") {
		t.Fatalf("pending %v, reply %q", rs, a.Text)
	}
}
