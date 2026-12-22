package orchestrator

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/gitsync"
	"baton/internal/projects"
	"baton/internal/satellite"
)

func (e *env) createSwitch(on bool, cap int) {
	e.t.Helper()
	if err := SetTelegramCreate(e.db, on, cap, "alex@example.com"); err != nil {
		e.t.Fatal(err)
	}
}

// newProjectFromTelegram stores a new-project card in the Telegram thread.
func (e *env) newProjectFromTelegram(answer, text string) Message {
	e.t.Helper()
	e.answer(answer, 0.01)
	m := e.askTelegram(text).Assistant
	if m.Proposal == nil || m.Proposal.NewProject == nil || m.State != StateProposed {
		e.t.Fatalf("not a new-project card: %+v", m)
	}
	return m
}

func (e *env) createFromTelegram(m Message) (Message, error) {
	return e.s.Apply(context.Background(), m.ID, Choice{Action: ActionCreate, Held: true}, "telegram:4242")
}

func firstBacklogOf(t *testing.T, e *env) []*backlog.Item {
	t.Helper()
	if len(e.creator.got) == 0 {
		t.Fatal("no project was created")
	}
	for _, f := range e.creator.got[len(e.creator.got)-1].Files {
		if f.Path == "BACKLOG.md" {
			doc, problems := backlog.Parse(f.Content)
			if len(problems) > 0 {
				t.Fatal(problems[0].Msg)
			}
			return doc.Items()
		}
	}
	t.Fatal("no BACKLOG.md in the first commit")
	return nil
}

func tagged(it *backlog.Item, tag string) bool { return slices.Contains(it.Tags, tag) }

// TestTelegramCreateSwitchOff: with the switch off (the default) Create from Telegram is refused,
// nothing reaches the creator, and the card stays actionable.
func TestTelegramCreateSwitchOff(t *testing.T) {
	e := newEnv(t)
	e.project("opsctl")
	m := e.newProjectFromTelegram(newProjectAnswer(), "start a garage door project")
	if _, err := e.createFromTelegram(m); !errors.Is(err, ErrNotFromHere) || !strings.Contains(err.Error(), "off") {
		t.Fatalf("err = %v", err)
	}
	if len(e.creator.got) != 0 {
		t.Fatal("a refused create reached the creator")
	}
	if got, _ := e.s.Get(m.ID); got.State != StateProposed {
		t.Fatalf("the card is %s after a refusal", got.State)
	}
	// turned on and off again
	e.createSwitch(true, 0)
	e.createSwitch(false, 0)
	if _, err := e.createFromTelegram(m); !errors.Is(err, ErrNotFromHere) {
		t.Fatalf("after turning it off: %v", err)
	}
	// the browser's Create does not depend on the switch
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionCreate}, "alex"); err != nil {
		t.Fatalf("browser create: %v", err)
	}
}

// TestTelegramCreateHeldByDefault: with the switch on and autostart off the project is made with
// the browser's code, its agents stay held and every first task is #held.
func TestTelegramCreateHeldByDefault(t *testing.T) {
	e := newEnv(t)
	e.project("opsctl")
	e.createSwitch(true, 0)
	m := e.newProjectFromTelegram(newProjectAnswer(), "start a garage door project")
	out, err := e.createFromTelegram(m)
	if err != nil {
		t.Fatal(err)
	}
	res := out.Result
	if out.State != StateFiled || res == nil || res.Created == nil || res.Created.Name != "garage-door" || res.Start != StartHeld {
		t.Fatalf("result = %+v", res)
	}
	items := firstBacklogOf(t, e)
	if len(items) != 2 {
		t.Fatalf("%d first tasks", len(items))
	}
	for _, it := range items {
		if !tagged(it, backlog.TagHeld) || it.Owner != "agent" || it.Status != backlog.Ready || !strings.Contains(it.Notes[0].Text, "from Telegram") {
			t.Fatalf("task %+v", it)
		}
	}
	if !satellite.AgentsHeld(e.db, res.Created.ProjectID) {
		t.Fatal("agents are allowed in the new project with autostart off")
	}
	var files = map[string]string{}
	for _, f := range e.creator.got[0].Files {
		files[f.Path] = string(f.Content)
	}
	if !strings.Contains(files["README.md"], "Created from Telegram") || !strings.Contains(e.creator.got[0].Message, "from Telegram") {
		t.Fatalf("provenance: %q / %q", files["README.md"], e.creator.got[0].Message)
	}
	if n := CreatedFromTelegramToday(e.db, e.s.Cfg, e.now); n != 1 {
		t.Fatalf("created today = %d", n)
	}
	// the same card cannot create twice
	if _, err := e.createFromTelegram(m); !errors.Is(err, ErrNotProposed) {
		t.Fatalf("second create: %v", err)
	}
	if len(e.creator.got) != 1 {
		t.Fatal("created twice")
	}
}

// TestTelegramCreateWithAutostart: both switches on: agents are allowed in the new project and its
// first tasks may start on their own, except a risk-tagged one, which stays held and tagged.
func TestTelegramCreateWithAutostart(t *testing.T) {
	e := newEnv(t)
	e.project("opsctl")
	e.createSwitch(true, 0)
	e.autostart(true)
	m := e.newProjectFromTelegram(strings.Replace(newProjectAnswer(), `"title":"Add the HTTP API","size":"m","body":""`, `"title":"Add the HTTP API","size":"m","body":"deploy it #prod"`, 1), "start a garage door project")
	out, err := e.createFromTelegram(m)
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.Start != StartAuto || satellite.AgentsHeld(e.db, out.Result.Created.ProjectID) {
		t.Fatalf("start %q, agents held %v", out.Result.Start, satellite.AgentsHeld(e.db, out.Result.Created.ProjectID))
	}
	items := firstBacklogOf(t, e)
	if tagged(items[0], backlog.TagHeld) {
		t.Fatalf("a plain first task is held: %+v", items[0])
	}
	if !tagged(items[1], backlog.TagHeld) || !tagged(items[1], "prod") {
		t.Fatalf("a #prod task must stay held and tagged: %+v", items[1])
	}
}

// TestTelegramCreateDailyCap: at most the configured number a day, then refused until tomorrow.
func TestTelegramCreateDailyCap(t *testing.T) {
	e := newEnv(t)
	e.project("opsctl")
	e.createSwitch(true, 2)
	answer := func(name string) string {
		return strings.Replace(newProjectAnswer(), `"name":"garage-door"`, `"name":"`+name+`"`, 1)
	}
	for i, name := range []string{"first-one", "second-one"} {
		m := e.newProjectFromTelegram(answer(name), "start "+name)
		if _, err := e.createFromTelegram(m); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	m := e.newProjectFromTelegram(answer("third-one"), "start third-one")
	if _, err := e.createFromTelegram(m); !errors.Is(err, ErrNotFromHere) || !strings.Contains(err.Error(), "limit of 2") {
		t.Fatalf("third: %v", err)
	}
	if len(e.creator.got) != 2 {
		t.Fatalf("creator calls = %d", len(e.creator.got))
	}
	e.now = time.Now().Add(72 * time.Hour) // a later day than any event recorded now (events carry the real clock)
	if _, err := e.createFromTelegram(m); err != nil {
		t.Fatalf("next day: %v", err)
	}
	// the cap is bounded
	if err := SetTelegramCreate(e.db, true, MaxTelegramCreateCap+1, "m"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cap over the maximum: %v", err)
	}
	if TelegramCreateCap(e.db) != 2 {
		t.Fatalf("cap = %d", TelegramCreateCap(e.db))
	}
}

// TestTelegramCreateRefusals: a name or text that mentions Yonder, an existing project and an
// existing repo are refused before anything is made; the answer never repeats the model's text.
func TestTelegramCreateRefusals(t *testing.T) {
	yonder := func(m string) string {
		return strings.Replace(newProjectAnswer(), `"summary":"Open the garage door from the phone."`, `"summary":"`+m+`"`, 1)
	}
	tests := []struct {
		name    string
		answer  string
		creator error
		want    string
	}{
		{"summary names Yonder", yonder("Tooling for the Yonder warehouse"), nil, "cannot be created from Telegram"},
		{"task names Yonder", strings.Replace(newProjectAnswer(), "Wire the relay", "Wire the yonder relay", 1), nil, "cannot be created from Telegram"},
		{"repo exists", newProjectAnswer(), gitsync.ErrRepoExists, "already exists in Forgejo"},
		{"directory exists", newProjectAnswer(), gitsync.ErrDirExists, "already exists"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.project("opsctl")
			e.createSwitch(true, 0)
			e.answer(tt.answer, 0.01)
			x, err := e.s.ProposeIn(context.Background(), e.telegram(), "start a garage door project", "")
			if err != nil {
				t.Fatal(err)
			}
			m := x.Assistant
			if m.Proposal == nil || m.Proposal.NewProject == nil {
				// the proposal itself was kept out (a Yonder mention never reaches a card): that is a refusal too
				if tt.creator != nil {
					t.Fatalf("no new-project card: %+v", m)
				}
				return
			}
			e.creator.err = tt.creator
			_, err = e.createFromTelegram(m)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
			if tt.creator == nil && len(e.creator.got) != 0 {
				t.Fatal("a refused create reached the creator")
			}
			n := CreatedFromTelegramToday(e.db, e.s.Cfg, e.now)
			if strings.Contains(strings.ToLower(err.Error()), "yonder") || n != 0 {
				t.Fatalf("answer %q, created today %d", err, n)
			}
		})
	}
}

// TestTelegramCreateNameOfAnExistingProject: the existing-name refusal of the browser applies.
func TestTelegramCreateNameOfAnExistingProject(t *testing.T) {
	e := newEnv(t)
	e.project("garage-door")
	e.createSwitch(true, 0)
	e.answer(newProjectAnswer(), 0.01)
	x, err := e.s.ProposeIn(context.Background(), e.telegram(), "start a garage door project", "")
	if err != nil {
		t.Fatal(err)
	}
	if m := x.Assistant; m.Proposal != nil && m.Proposal.NewProject != nil {
		if _, err := e.createFromTelegram(m); !errors.Is(err, ErrInvalid) {
			t.Fatalf("err = %v", err)
		}
	}
	if len(e.creator.got) != 0 {
		t.Fatal("an existing project was created again")
	}
	_ = projects.TrackTracked
}

// TestTelegramCreateYonderNeverReachesTheCreator: a card that names Yonder (stored directly, as if
// the model's answer had got through) is refused by Apply itself with an answer that does not say
// why and does not echo the text.
func TestTelegramCreateYonderNeverReachesTheCreator(t *testing.T) {
	tasks := []Task{{Title: "Wire the relay", Size: "m"}}
	tests := []struct {
		name string
		np   NewProject
		task Task
	}{
		{"reserved name", NewProject{Name: "yonder-tools", Summary: "x"}, tasks[0]},
		{"summary", NewProject{Name: "garage-door", Summary: "For the YONDER warehouse"}, tasks[0]},
		{"brain folder", NewProject{Name: "garage-door", Summary: "x", BrainFolder: "02_Projects/Yonder"}, tasks[0]},
		{"task title", NewProject{Name: "garage-door", Summary: "x"}, Task{Title: "Fix Yonder sync", Size: "s"}},
		{"task body", NewProject{Name: "garage-door", Summary: "x"}, Task{Title: "Fix sync", Size: "s", Body: "see yonder docs"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.createSwitch(true, 0)
			np := tt.np
			id, err := e.s.insert(Message{Thread: e.s.TelegramThread(), Role: "assistant", State: StateProposed,
				Proposal: &Proposal{Reply: "ok", NewProject: &np, Tasks: []Task{tt.task}, Source: SourceModel}})
			if err != nil {
				t.Fatal(err)
			}
			_, err = e.s.Apply(context.Background(), id, Choice{Action: ActionCreate, Held: true}, "telegram:4242")
			if !errors.Is(err, ErrNotFromHere) || !strings.Contains(err.Error(), "cannot be created from Telegram") || strings.Contains(strings.ToLower(err.Error()), "yonder") {
				t.Fatalf("err = %v", err)
			}
			if len(e.creator.got) != 0 {
				t.Fatal("the creator was reached")
			}
			if m, _ := e.s.Get(id); m.State != StateProposed {
				t.Fatalf("card state %s", m.State)
			}
		})
	}
}
