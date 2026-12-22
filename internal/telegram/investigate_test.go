package telegram

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"

	"baton/internal/dispatch"
)

// T-67: an investigation on Telegram is a card with Investigate; the tap starts the read-only run.
func TestInvestigateButton(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	if _, err := e.db.Exec(`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES (?, 'server', 0)`, p.ID); err != nil {
		t.Fatal(err)
	}
	e.autostart(true)
	var mu sync.Mutex
	var jobs []dispatch.RoutineJob
	e.svc.Investigate = func(_ context.Context, job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
		mu.Lock()
		jobs = append(jobs, job)
		mu.Unlock()
		job.Admitted()
		return dispatch.RoutineResult{Run: dispatch.Run{ID: "r-q1", ItemID: job.ItemID, State: dispatch.StateDone}, Text: "Yes, it is built."}, nil
	}
	var notes []string
	e.svc.Notify = func(_ context.Context, text string) error {
		mu.Lock()
		defer mu.Unlock()
		notes = append(notes, text)
		return nil
	}
	long := "Is the parser built? " + strings.Repeat("Check nested quotes, escapes and comments too. ", 8)
	e.agent.answer(fmt.Sprintf(`{"reply":"An agent can check the code.","project_id":null,"new_project":null,"tasks":[],"start":false,"confidence":0.8,"alternatives":[],"investigate":{"project_id":%q,"question":%q}}`, p.ID, long), 0.001)
	e.handle(msg(1, "is the parser built in alpha?"))
	sends := e.api.of("sendMessage")
	card := sends[len(sends)-1]
	rows := buttons(t, card)
	text := fmt.Sprint(card.Body["text"])
	if len(rows) != 1 || len(rows[0]) != 2 || rows[0][0].Text != "Investigate" || rows[0][1].Text != "Dismiss" ||
		!strings.Contains(text, "Investigation in alpha") || !strings.Contains(text, "Question: Is the parser built?") || !strings.Contains(text, "up to $1.00") {
		t.Fatalf("card %q %+v", text, rows)
	}
	mu.Lock()
	n := len(jobs)
	mu.Unlock()
	if n != 0 {
		t.Fatal("a run started before the tap")
	}
	e.handle(press(2, rows[0][0].Data))
	e.svc.WaitInvestigations()
	if e.toast() != "Started." || !strings.Contains(e.lastSent(), "in alpha") {
		t.Fatalf("toast %q last %q", e.toast(), e.lastSent())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(jobs) != 1 || len(notes) != 1 || !strings.Contains(notes[0], "Yes, it is built.") {
		t.Fatalf("jobs %d notes %q", len(jobs), notes)
	}
	// The question the card showed is exactly the agent's QUESTION block.
	shown := ""
	for _, line := range strings.Split(text, "\n") {
		if q, ok := strings.CutPrefix(line, "Question: "); ok {
			shown = q
		}
	}
	m := regexp.MustCompile(`<<<QUESTION ([0-9a-f]{16})\n`).FindStringSubmatchIndex(jobs[0].Prompt)
	if m == nil {
		t.Fatalf("no QUESTION block:\n%s", jobs[0].Prompt)
	}
	rest := jobs[0].Prompt[m[1]:]
	got := rest[:strings.Index(rest, "\nEND-"+jobs[0].Prompt[m[2]:m[3]]+">>>")]
	if shown == "" || got != shown || strings.HasSuffix(long, shown) {
		t.Fatalf("card showed %q, agent got %q", shown, got)
	}
}

// The Investigate tap waits for the dispatcher: it runs beside the update loop like Create.
func TestInvestigateIsASlowButton(t *testing.T) {
	if !slowButton(cbData(actInvestigate, 1, "")) || slowButton(cbData(actDismiss, 1, "")) {
		t.Fatal("slowButton")
	}
}
