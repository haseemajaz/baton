package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"

	"baton/internal/backlog"
)

// TestTelegramChannelOwnThreadAndModel: Telegram has its own thread and model, offers server and
// Mac projects that are not Yonder, hides Yonder titles, and never starts anything.
func TestTelegramChannelOwnThreadAndModel(t *testing.T) {
	e := newEnv(t)
	e.s.Cfg.Telegram.Model = "haiku"
	p := e.project("alpha", "plain task", "Yonder secret thing")
	e.macProject("d-0123abcd", "mac1", "Macproj", "mac item")
	np := e.project("yonderproj")
	if _, err := e.db.Exec(`UPDATE projects SET profile = 'yonder' WHERE id = ?`, np.ID); err != nil {
		t.Fatal(err)
	}
	e.answer(out(p.ID, "A task"), 0.01)

	x, err := e.s.ProposeIn(context.Background(), e.s.TelegramChannel("facts here"), "alpha: do a task", "")
	if err != nil {
		t.Fatal(err)
	}
	if e.agent.models[0] != "haiku" {
		t.Fatalf("model = %q", e.agent.models[0])
	}
	if x.User.Thread != e.s.TelegramThread() || x.User.Thread == e.s.Thread() {
		t.Fatalf("thread %q: telegram %q browser %q", x.User.Thread, e.s.TelegramThread(), e.s.Thread())
	}
	prompt := e.agent.last()
	if !strings.Contains(prompt, "Macproj") || strings.Contains(prompt, "yonderproj") || strings.Contains(prompt, "Yonder secret thing") || !strings.Contains(prompt, "facts here") || !strings.Contains(prompt, "300 characters") {
		t.Fatalf("prompt: Mac project missing, Yonder project or title present, or facts missing:\n%s", prompt)
	}
	if x.Assistant.Proposal == nil || x.Assistant.Proposal.Start {
		t.Fatalf("proposal = %+v", x.Assistant.Proposal)
	}
	// The browser thread stays empty, and its model is the orchestrator's.
	if ms, _ := e.s.Messages(e.s.Thread(), 10); len(ms) != 0 {
		t.Fatalf("browser thread got %d messages", len(ms))
	}
	e.answer(out(p.ID, "B"), 0.01)
	e.ask("alpha: web", "")
	if e.agent.models[1] != "sonnet" {
		t.Fatalf("browser model = %q", e.agent.models[1])
	}
	// A message naming a Mac project fixes it (it is offered); a Yonder project's name is treated like
	// a name that does not exist: the message goes to the model, nothing is refused or confirmed.
	e.answer(out(""), 0.01)
	x, err = e.s.ProposeIn(context.Background(), e.s.TelegramChannel(""), "Macproj: do it", "")
	if err != nil || x.Assistant.Proposal == nil || !x.Assistant.Proposal.Mac || !x.Assistant.Proposal.Fixed {
		t.Fatalf("Mac prefix: %+v err %v", x.Assistant, err)
	}
	n := e.agent.calls()
	e.answer(out(""), 0.01)
	x, err = e.s.ProposeIn(context.Background(), e.s.TelegramChannel(""), "yonderproj: do it", "")
	if err != nil || e.agent.calls() != n+1 || strings.Contains(x.Assistant.Text, "yonderproj") || strings.Contains(x.Assistant.Text, "not available") {
		t.Fatalf("answer %q err %v calls %d", x.Assistant.Text, err, e.agent.calls())
	}
}

func TestAddHeld(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	e.pseudonym("d-0123abcd", "yonder-7")
	nid := e.project("yonderproj")
	if _, err := e.db.Exec(`UPDATE projects SET profile = 'yonder' WHERE id = ?`, nid.ID); err != nil {
		t.Fatal(err)
	}

	res, err := e.s.AddHeld(context.Background(), "ALPHA", "do it @alex p1", "telegram:1", LangEN)
	if err != nil {
		t.Fatal(err)
	}
	it := readItems(t, p)[0]
	if res.Items[0].ID != it.ID || it.Title != "do it" || it.Owner != "agent" || !hasTag(it, backlog.TagHeld) || it.Status != backlog.Ready {
		t.Fatalf("item = %+v result %+v", it, res)
	}
	if !strings.Contains(res.Message, "held") || len(e.sat.cmds) != 0 || len(e.runs) != 0 {
		t.Fatalf("message %q, commands %d, runs %v", res.Message, len(e.sat.cmds), e.runs)
	}
	for name, want := range map[string]error{"yonder-7": ErrInvalid, "yonderproj": ErrInvalid, "nosuch": ErrInvalid} {
		if _, err := e.s.AddHeld(context.Background(), name, "x", "w", LangEN); !errors.Is(err, want) {
			t.Errorf("AddHeld(%q) = %v, want %v", name, err, want)
		}
	}
	if _, err := e.s.AddHeld(context.Background(), "alpha", "@alex #x", "w", LangEN); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty title: %v", err)
	}
	if n := len(e.sat.cmds); n != 0 {
		t.Fatalf("a Mac command was queued by a refused filing: %d", n)
	}
}

func hasTag(it *backlog.Item, tag string) bool {
	for _, t := range it.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

// TestHeldApplyNeverRuns: a held filing refuses File and run; a Mac project is queued held.
func TestHeldApplyNeverRuns(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	e.macProject("d-0123abcd", "mac1", "Macproj", "mac item")
	e.answer(out(p.ID, "A"), 0.01)
	x := e.ask("alpha: a", "")
	id := x.Assistant.ID
	if _, err := e.s.Apply(context.Background(), id, Choice{Action: ActionFileRun, Held: true}, "tg"); !errors.Is(err, ErrNotFromHere) {
		t.Fatalf("File and run while held = %v", err)
	}
	if len(e.runs) != 0 || len(e.sat.cmds) != 0 || len(readItems(t, p)) != 0 {
		t.Fatal("something was filed or started")
	}
	m, err := e.s.Apply(context.Background(), id, Choice{Action: ActionFile, Held: true}, "tg")
	if err != nil || m.State != StateFiled || len(e.runs) != 0 {
		t.Fatalf("held file = %+v %v runs %v", m, err, e.runs)
	}
	if it := readItems(t, p)[0]; !hasTag(it, backlog.TagHeld) {
		t.Fatalf("filed without #held: %+v", it)
	}
}

// TestShortChannelNeverFilesAsTyped: on the phone, a missing model (daily cap reached, model failing)
// is a plain reply, never a "file this as typed" proposal for what may be a status question.
func TestShortChannelNeverFilesAsTyped(t *testing.T) {
	e := newEnv(t)
	e.project("alpha", "plain task")
	ctx := context.Background()
	ch := e.s.TelegramChannel("facts")
	check := func(what string, x Exchange, err error) {
		t.Helper()
		if err != nil || x.Assistant.Proposal != nil || x.Assistant.State == StateProposed ||
			!strings.Contains(x.Assistant.Text, "not available now") || !strings.Contains(x.Assistant.Text, "/add") {
			t.Fatalf("%s: %+v %v", what, x.Assistant, err)
		}
	}
	// The model fails.
	e.agent.err = errors.New("boom")
	x, err := e.s.ProposeIn(ctx, ch, "alpha: how is it going", "")
	check("model failing", x, err)
	e.agent.err = nil
	// The daily cap is reached.
	e.s.Cfg.Orchestrator.DailyUSD = 0.05
	e.answer(out("", "A"), 0.06)
	e.ask("alpha: one", "")
	n := e.agent.calls()
	x, err = e.s.ProposeIn(ctx, ch, "alpha: how is it going", "")
	check("cap reached", x, err)
	if e.agent.calls() != n {
		t.Fatal("the model was called over the cap")
	}
	// The browser chat still falls back to the rules.
	if got := e.ask("alpha: two", "").Assistant.Proposal; got == nil || got.Source != SourceRules {
		t.Fatalf("browser fallback = %+v", got)
	}
}

// A Mac project the Mac itself calls work keeps the server's work profile in the catalogue, whatever
// profile name the Mac uses, so the Telegram rules (which ask the server's policy) hide it.
func TestCatalogueFoldsTheMacsWorkFlagIntoTheProfile(t *testing.T) {
	e := newEnv(t)
	e.satRow("d-0123abcd", "project", "shop", map[string]any{"project_id": "shop", "name": "Shop", "profile": "acme", "upload": true, "work": true})
	e.satRow("d-0123abcd", "project", "garden", map[string]any{"project_id": "garden", "name": "Garden", "profile": "private", "upload": true})
	c, err := e.s.Catalogue()
	if err != nil {
		t.Fatal(err)
	}
	shop, ok := c.ByName("Shop")
	if !ok || !e.s.Cfg.IsWork(shop.Profile) {
		t.Fatalf("shop entry = %+v, %v", shop, ok)
	}
	if garden, ok := c.ByName("Garden"); !ok || e.s.Cfg.IsWork(garden.Profile) {
		t.Fatalf("garden entry = %+v, %v", garden, ok)
	}
}
