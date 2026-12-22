package orchestrator

import (
	"errors"
	"testing"
)

func TestThreadsListSearchAndOpen(t *testing.T) {
	e := newEnv(t)
	first := e.s.Thread()
	add := func(thread, role, text string) {
		t.Helper()
		if _, err := e.s.insert(Message{Thread: thread, Role: role, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	add(first, "user", "retry the\n webhook 100%")
	add(first, "assistant", "Filed as T-4.")
	second := e.s.Clear()
	add(second, "user", "label printer")
	tg := e.s.TelegramThread()
	add(tg, "user", "webhook from the phone")
	old := tg
	tg = e.s.ClearTelegram() // an earlier Telegram conversation stays Telegram's
	add(tg, "user", "phone again")
	add("legacy-1", "user", "phone from before the prefix")
	add(second, "assistant", "Zaplatit Účet")

	list, err := e.s.Threads("")
	if err != nil || len(list) != 2 || list[0].ID != second || !list[0].Current || list[1].ID != first || list[1].Current ||
		list[1].Title != "retry the webhook 100%" || list[1].Messages != 2 {
		t.Fatalf("threads %+v %v", list, err)
	}
	for q, want := range map[string]int{"t-4": 1, "účet": 1, "100%": 1, "%": 1, "_": 0, "phone": 0, "nothing": 0} {
		if got, err := e.s.Threads(q); err != nil || len(got) != want {
			t.Errorf("search %q: %d threads, want %d (%v)", q, len(got), want, err)
		}
	}
	if err := e.s.OpenThread(first); err != nil || e.s.Thread() != first {
		t.Fatalf("open: %v, current %s", err, e.s.Thread())
	}
	for _, id := range []string{"", "t0-none", webThreadPrefix + "none", tg, old, "legacy-1"} {
		if err := e.s.OpenThread(id); !errors.Is(err, ErrNotFound) {
			t.Errorf("open %q: %v", id, err)
		}
	}
	if e.s.Thread() != first {
		t.Fatal("a refused open changed the thread")
	}
}

func TestModelOfOneMessage(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	for _, tc := range []struct{ ask, want string }{{"opus", "opus"}, {"", "sonnet"}} {
		ch, err := e.s.WebChannelWith(tc.ask)
		if err != nil {
			t.Fatal(err)
		}
		e.answer(out(p.ID, "X"), 0)
		if _, err := e.s.ProposeIn(t.Context(), ch, "opsctl: x", ""); err != nil {
			t.Fatal(err)
		}
		if n := len(e.agent.models) - 1; e.agent.models[n] != tc.want || e.agent.caps[n] != 0.20 {
			t.Fatalf("model %q cap %v", e.agent.models[n], e.agent.caps[n])
		}
	}
	if _, err := e.s.WebChannelWith("--dangerous"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown model: %v", err)
	}
}
