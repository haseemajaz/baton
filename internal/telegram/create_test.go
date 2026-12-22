package telegram

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/backlog"
	"baton/internal/gitsync"
	"baton/internal/orchestrator"
	"baton/internal/projects"
	"baton/internal/satellite"
)

// fakeCreator stands in for gitsync.Repos.CreateProject: it registers the project like the real one
// (tracked, homed on the server, agents held) and records the first commit's files.
type fakeCreator struct {
	e   *env
	got []gitsync.NewProject
	err error
}

func (c *fakeCreator) CreateProject(_ context.Context, np gitsync.NewProject) (gitsync.CreatedProject, error) {
	c.got = append(c.got, np)
	if c.err != nil {
		return gitsync.CreatedProject{}, c.err
	}
	dir := filepath.Join(c.e.svc.Cfg.Server.ReposDir, np.Name)
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		return gitsync.CreatedProject{}, err
	}
	p := projects.Project{ID: projects.ID(dir), Path: dir, Name: np.Name, Profile: "private", Git: true}
	if _, err := projects.Sync(c.e.db, []projects.Project{p}); err != nil {
		return gitsync.CreatedProject{}, err
	}
	if err := projects.SetTrack(c.e.db, p.ID, projects.TrackTracked); err != nil {
		return gitsync.CreatedProject{}, err
	}
	if _, err := c.e.db.Exec(`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES (?, 'server', 1)`, p.ID); err != nil {
		return gitsync.CreatedProject{}, err
	}
	return gitsync.CreatedProject{ProjectID: p.ID, Dir: dir, Repo: "baton/" + np.Name, CloneURL: "ssh://git@forgejo/baton/" + np.Name + ".git"}, nil
}

func (e *env) creator() *fakeCreator {
	e.t.Helper()
	c := &fakeCreator{e: e}
	e.svc.Projects = c
	return c
}

func (e *env) createSwitch(on bool, cap int) {
	e.t.Helper()
	if err := orchestrator.SetTelegramCreate(e.db, on, cap, "alex@example.com"); err != nil {
		e.t.Fatal(err)
	}
}

func newProjectCard(name, reply string) string {
	return fmt.Sprintf(`{"reply":%q,"project_id":null,"new_project":{"name":%q,"summary":"A small tool.","brain_folder":""},`+
		`"tasks":[{"title":"Scaffold it","size":"s","body":"a skeleton","after_previous":false}],"start":false,"confidence":0.8,"alternatives":[]}`, reply, name)
}

// createCard asks for a new project and returns the card's message and the Create button's data.
func (e *env) createCard(updateID int64, name, text string) (call, [][]Button) {
	e.t.Helper()
	e.agent.answer(newProjectCard(name, "A new project, "+name+"."), 0.001)
	e.handle(msg(updateID, text))
	sends := e.api.of("sendMessage")
	last := sends[len(sends)-1]
	return last, buttons(e.t, last)
}

func (e *env) toast() string {
	e.t.Helper()
	cbs := e.api.of("answerCallbackQuery")
	if len(cbs) == 0 {
		e.t.Fatal("no callback answer")
	}
	return fmt.Sprint(cbs[len(cbs)-1].Body["text"])
}

// TestCreateButtonOnlyWithTheSwitch: the card of a proposed new project links to the browser while
// "Telegram may create projects" is off (the default) and carries a Create button when it is on.
func TestCreateButtonOnlyWithTheSwitch(t *testing.T) {
	e := newEnv(t)
	e.creator()
	e.project("alpha")
	card, rows := e.createCard(1, "newthing", "start a new project called newthing")
	if text := fmt.Sprint(card.Body["text"]); !strings.Contains(text, "https://baton.example.test/#/ask") || len(rows) != 1 || len(rows[0]) != 1 || rows[0][0].Text != "Dismiss" {
		t.Fatalf("switch off: %q %+v", text, rows)
	}
	e.createSwitch(true, 0)
	card, rows = e.createCard(2, "newthing", "start a new project called newthing")
	text := fmt.Sprint(card.Body["text"])
	if len(rows) != 1 || len(rows[0]) != 2 || rows[0][0].Text != "Create" || rows[0][1].Text != "Dismiss" || len(rows[0][0].Data) > 64 {
		t.Fatalf("switch on: %q %+v", text, rows)
	}
	if !strings.Contains(text, "New project: newthing") || !strings.Contains(text, "Scaffold it") {
		t.Fatalf("card text = %q", text)
	}
}

// TestCreateFromTheButton: pressing Create makes the project with the browser's code, tells the owner
// the name with a link, and holds its tasks and agents while autostart is off.
func TestCreateFromTheButton(t *testing.T) {
	e := newEnv(t)
	c := e.creator()
	e.project("alpha")
	e.createSwitch(true, 0)
	_, rows := e.createCard(1, "newthing", "start a new project called newthing")
	e.handle(press(2, rows[0][0].Data))
	if len(c.got) != 1 || c.got[0].Name != "newthing" || !strings.Contains(c.got[0].Message, "Telegram") {
		t.Fatalf("creator got %+v", c.got)
	}
	last := e.lastSent()
	if !strings.Contains(last, "Created project newthing with 1 task(s)") || !strings.Contains(last, "held") || !strings.Contains(last, "https://baton.example.test/#/projects") {
		t.Fatalf("confirmation = %q", last)
	}
	if e.toast() != "Created." || len(e.api.of("editMessageReplyMarkup")) != 1 {
		t.Fatalf("toast %q markup edits %d", e.toast(), len(e.api.of("editMessageReplyMarkup")))
	}
	for _, f := range c.got[0].Files {
		if f.Path == "BACKLOG.md" {
			doc, _ := backlog.Parse(f.Content)
			if it := doc.Items()[0]; !contains(it.Tags, backlog.TagHeld) {
				t.Fatalf("first task %+v", it)
			}
		}
	}
	if got := PanelOf(e.db).Ignored; got != 0 {
		t.Fatalf("ignored = %d", got)
	}
	// a second press (double tap) creates nothing again
	e.handle(press(3, rows[0][0].Data))
	if len(c.got) != 1 {
		t.Fatal("created twice")
	}
}

// TestCreateWithAutostart: both switches on, the confirmation says agents are allowed.
func TestCreateWithAutostart(t *testing.T) {
	e := newEnv(t)
	e.creator()
	e.project("alpha")
	e.createSwitch(true, 0)
	e.autostart(true)
	_, rows := e.createCard(1, "newthing", "start a new project called newthing")
	e.handle(press(2, rows[0][0].Data))
	if last := e.lastSent(); !strings.Contains(last, "Agents are allowed there") || !strings.Contains(last, "#security and #prod") {
		t.Fatalf("confirmation = %q", last)
	}
}

// TestCreateRefusedWhenTheSwitchWasTurnedOff: a card made while the switch was on does not work
// after it is turned off; nothing is created and the toast says why.
func TestCreateRefusedWhenTheSwitchWasTurnedOff(t *testing.T) {
	e := newEnv(t)
	c := e.creator()
	e.project("alpha")
	e.createSwitch(true, 0)
	_, rows := e.createCard(1, "newthing", "start a new project called newthing")
	e.createSwitch(false, 0)
	e.handle(press(2, rows[0][0].Data))
	if len(c.got) != 0 || !strings.Contains(e.toast(), "off") {
		t.Fatalf("created %d, toast %q", len(c.got), e.toast())
	}
	// a Create press with the switch never on (a forged callback) is refused the same way
	e.handle(press(3, "n:99999"))
	if len(c.got) != 0 {
		t.Fatal("a forged callback created a project")
	}
}

// TestCreateStrangersAreIgnored: another user, in the right chat or in another chat, cannot press
// Create: the update is counted and never answered, and nothing is made.
func TestCreateStrangersAreIgnored(t *testing.T) {
	e := newEnv(t)
	c := e.creator()
	e.project("alpha")
	e.createSwitch(true, 0)
	_, rows := e.createCard(1, "newthing", "start a new project called newthing")
	before := len(e.api.calls)
	otherUser := Update{UpdateID: 5, CallbackQuery: &Callback{ID: "x1", From: User{ID: 999}, Data: rows[0][0].Data, Message: &Message{MessageID: 7, Chat: Chat{ID: testChat, Type: "supergroup"}}}}
	otherChat := Update{UpdateID: 6, CallbackQuery: &Callback{ID: "x2", From: User{ID: testUser}, Data: rows[0][0].Data, Message: &Message{MessageID: 7, Chat: Chat{ID: 999, Type: "private"}}}}
	e.handle(otherUser)
	e.handle(otherChat)
	if len(c.got) != 0 || len(e.api.calls) != before || PanelOf(e.db).Ignored != 2 {
		t.Fatalf("created %d, new calls %d, ignored %d", len(c.got), len(e.api.calls)-before, PanelOf(e.db).Ignored)
	}
}

// TestCreateDailyCap: past the cap the press is refused with the limit, nothing is created.
func TestCreateDailyCap(t *testing.T) {
	e := newEnv(t)
	c := e.creator()
	e.project("alpha")
	e.createSwitch(true, 1)
	_, rows := e.createCard(1, "first-one", "start a new project called first-one")
	e.handle(press(2, rows[0][0].Data))
	_, rows = e.createCard(3, "second-one", "start a new project called second-one")
	e.handle(press(4, rows[0][0].Data))
	if len(c.got) != 1 || !strings.Contains(e.toast(), "limit of 1") {
		t.Fatalf("created %d, toast %q", len(c.got), e.toast())
	}
}

// TestCreateRefusals: an existing project and a repo that exists are refused by the browser's
// code; a restricted-term name never reaches a card, and none of it echoes the name back as an answer.
func TestCreateRefusals(t *testing.T) {
	e := newEnv(t)
	c := e.creator()
	e.project("alpha")
	e.createSwitch(true, 0)
	c.err = gitsync.ErrRepoExists
	_, rows := e.createCard(1, "newthing", "start a new project called newthing")
	e.handle(press(2, rows[0][0].Data))
	if !strings.Contains(e.toast(), "already exists") {
		t.Fatalf("toast %q", e.toast())
	}
	c.err = nil
	e.agent.answer(newProjectCard("yonder-tools", "A Yonder project."), 0.001)
	e.handle(msg(3, "start a new project called yonder-tools"))
	for _, s := range e.api.of("sendMessage") {
		if b := buttons(t, s); len(b) > 0 && len(b[0]) > 0 && b[0][0].Text == "Create" && strings.Contains(strings.ToLower(fmt.Sprint(s.Body["text"])), "yonder") {
			t.Fatalf("a work card offers Create: %v", s.Body["text"])
		}
	}
	got := len(c.got)
	e.handle(press(4, "n:99999"))
	if len(c.got) != got {
		t.Fatal("a work project was created")
	}
}

// TestCreateInCzech: Baton's own words follow the language of the conversation.
func TestCreateInCzech(t *testing.T) {
	e := newEnv(t)
	e.creator()
	e.project("alpha")
	e.createSwitch(true, 0)
	e.agent.answer(newProjectCard("novy-nastroj", "Nový projekt pro tebe."), 0.001)
	e.handle(msg(1, "založ nový projekt novy-nastroj, ať můžu otevírat garáž"))
	rows := buttons(t, e.api.of("sendMessage")[0])
	if rows[0][0].Text != "Vytvořit" {
		t.Fatalf("buttons %+v", rows)
	}
	e.handle(press(2, rows[0][0].Data))
	if last := e.lastSent(); !strings.Contains(last, "Vytvořen projekt novy-nastroj") || !strings.Contains(last, "pozastaveni") {
		t.Fatalf("confirmation = %q", last)
	}
	_ = satellite.HomeServer
}
