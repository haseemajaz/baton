package main

import (
	"log/slog"
	"testing"

	"baton/internal/config"
	"baton/internal/notify"
	"baton/internal/satellite"
	"baton/internal/schedule"
	"baton/internal/web"
)

// A Mac's work project is named nowhere in the server's own projects table; its name must still stay
// in Baton, however the accents are written. A private Mac project's reminder keeps its text.
func TestReminderFilterKnowsMacProjects(t *testing.T) {
	e := opsEnv(t)
	e.cfg = config.Default()
	e.cfg.WorkProfileName = "acme"
	if _, err := e.db.Exec(`INSERT INTO devices (id, name, token_hash, created, last_seen, revoked) VALUES ('d-0123abcd', 'Mac', 'x', 1, 1, 0)`); err != nil {
		t.Fatal(err)
	}
	for key, payload := range map[string]string{
		"w1": `{"project_id":"w1","name":"Účetní Portál","profile":"acme","upload":true}`,
		"p1": `{"project_id":"p1","name":"garage","profile":"private","upload":true}`,
	} {
		if _, err := e.db.Exec(`INSERT INTO sat_state (device, kind, key, payload, updated) VALUES ('d-0123abcd', 'project', ?, ?, 1)`, key, payload); err != nil {
			t.Fatal(err)
		}
	}
	hidden := reminderFilter(e)
	work, private := satellite.MacProjectID("d-0123abcd", "w1"), satellite.MacProjectID("d-0123abcd", "p1")
	for _, c := range []struct {
		r    schedule.Reminder
		want bool
	}{
		{schedule.Reminder{Text: "restart ucetni portal"}, true},
		{schedule.Reminder{Text: "restart ÚČETNÍ PORTÁL"}, true},
		{schedule.Reminder{Text: "restart it", Project: work}, true},
		{schedule.Reminder{Text: "wash the car", Project: private}, false},
		{schedule.Reminder{Text: "wash the car", Project: "d-0123abcd.gone"}, true},
	} {
		if got := hidden(c.r); got != c.want {
			t.Errorf("hidden(%+v) = %v", c.r, got)
		}
	}
}

// A local Baton without a desktop notifier cannot deliver: the reminder is refused.
func TestLocalRemindersNeedADesktopNotifier(t *testing.T) {
	e := opsEnv(t)
	e.cfg = config.Default()
	t.Setenv("PATH", t.TempDir())
	s := &serve{web: &web.Server{}}
	s.wireReminders(e, slog.Default(), notify.SenderFunc(notify.Desktop), nil, false)
	if s.web.CanRemind == nil || s.web.CanRemind() {
		t.Fatal("a reminder would be accepted with nothing to deliver it")
	}
}
