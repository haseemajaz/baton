package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"baton/internal/notify"
)

// T-72: `baton routines spread` previews, and applies only with --yes.
func TestRoutinesSpreadCommand(t *testing.T) {
	newHome(t)
	runOK(t, "scan")
	e, err := openEnv()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for _, p := range []string{"p1", "p2", "p3"} {
		if _, err := e.db.Exec(`INSERT INTO routines (name, kind, project_id, schedule, size, ready_target, max_new, max_size, created, updated)
			VALUES (?, 'plan', ?, '{"kind":"daily","time":"08:00"}', 's', 3, 2, 's', ?, ?)`, "plan "+p, p, now, now); err != nil {
			t.Fatal(err)
		}
	}
	e.close()
	out := runOK(t, "routines", "spread")
	if strings.Count(out, "08:00 ->") != 2 || !strings.Contains(out, "--yes") {
		t.Fatalf("preview = %q", out)
	}
	if again := runOK(t, "routines", "spread"); again != out {
		t.Fatal("the preview changed something")
	}
	var sent []string
	routinesAlert = func(*env) notify.Sender {
		return notify.SenderFunc(func(title, body string) error { sent = append(sent, title+": "+body); return nil })
	}
	t.Cleanup(func() { routinesAlert = func(e *env) notify.Sender { return alertSender(e, slog.Default()) } })
	i := strings.Index(out, "--yes ")
	digest := strings.TrimSpace(out[i+len("--yes "):])
	// a digest that is not the preview's applies nothing
	var b bytes.Buffer
	if code := run([]string{"routines", "spread", "--yes", "0000000000000000"}, &b); code == 0 || len(sent) != 0 {
		t.Fatalf("a stale digest applied: %d %q", code, b.String())
	}
	if out := runOK(t, "routines", "spread", "--yes", digest); !strings.Contains(out, "moved 2 routine(s)") {
		t.Fatalf("apply = %q", out)
	}
	if len(sent) != 1 || sent[0] != "Routines re-timed: 2 plan routine(s) moved to spread start times" {
		t.Fatalf("alerts = %q", sent)
	}
	if out := runOK(t, "routines", "spread"); !strings.Contains(out, "nothing to spread") {
		t.Fatalf("after apply = %q", out)
	}
	for _, bad := range [][]string{{"routines"}, {"routines", "list"}, {"routines", "spread", "--now"}, {"routines", "spread", "--yes"}} {
		var b bytes.Buffer
		if code := run(bad, &b); code != 2 {
			t.Errorf("baton %v exited %d, want 2", bad, code)
		}
	}
}
