package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"baton/internal/backlog"
	"baton/internal/projects"
	"baton/internal/satellite"
)

func twoTasks(project string) string {
	return `{"reply":"Two steps.","project_id":"` + project + `","tasks":[` +
		`{"title":"Add the endpoint","size":"s","body":"returns 200\nand a version"},` +
		`{"title":"Document it","size":"s","body":"in the README","after_previous":true}],"start":true,"confidence":0.8,"alternatives":[]}`
}

func (e *env) proposed(project projects.Project) Message {
	e.t.Helper()
	e.answer(twoTasks(project.ID), 0)
	return e.ask("opsctl: add an endpoint and document it", "").Assistant
}

func TestApplyFilesTasks(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl", "Existing task")
	m := e.proposed(p)
	out, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile}, "alex@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if out.State != StateFiled || out.Result == nil || len(out.Result.Items) != 2 || len(e.runs) != 0 {
		t.Fatalf("result = %+v runs %v", out.Result, e.runs)
	}
	items := readItems(t, p)
	if len(items) != 3 {
		t.Fatalf("%d items", len(items))
	}
	first, second := items[1], items[2]
	if first.Title != "Add the endpoint" || first.Status != backlog.Ready || first.Owner != "agent" || first.Size != "s" {
		t.Fatalf("first = %+v", first)
	}
	if len(first.Notes) != 1 || first.Notes[0].Key != backlog.KeyContext || first.Notes[0].Text != "from Ask, 2026-12-19" {
		t.Fatalf("notes = %+v", first.Notes)
	}
	if strings.Join(first.Body, "|") != "> returns 200|> and a version" {
		t.Fatalf("body = %q", first.Body)
	}
	if deps := second.Dependencies(); len(deps) != 1 || deps[0] != first.ID {
		t.Fatalf("second waits for %v, want %s", deps, first.ID)
	}
	if out.Result.Items[0].ID != first.ID || out.Result.Items[1].ID != second.ID {
		t.Fatalf("refs = %+v", out.Result.Items)
	}
	var n int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = 'item_added'`).Scan(&n); err != nil || n < 2 {
		t.Fatalf("item_added events = %d %v", n, err)
	}
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = 'backlog' AND text LIKE 'Ask:%alex@example.com%'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("Ask audit events = %d %v", n, err)
	}
	// A card is acted on once.
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile}, "alex"); !errors.Is(err, ErrNotProposed) {
		t.Fatalf("second apply: %v", err)
	}
	if got := readItems(t, p); len(got) != 3 {
		t.Fatalf("second apply filed again: %d items", len(got))
	}
}

func TestApplyFileAndRunStartsTheFirstTask(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	m := e.proposed(p)
	out, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFileRun}, "alex")
	if err != nil {
		t.Fatal(err)
	}
	items := readItems(t, p)
	if out.State != StateStarted || out.Result.RunID != "run-1" || len(e.runs) != 1 || e.runs[0] != p.ID+"/"+items[0].ID {
		t.Fatalf("state %q result %+v runs %v", out.State, out.Result, e.runs)
	}
	// The second task waits (After T-N), as the dispatcher reads it.
	doc, _ := backlog.OpenStore(p.Path).Load()
	if w := doc.Waiting(doc.Find(items[1].ID)); len(w) != 1 {
		t.Fatalf("second task waits for %v", w)
	}
}

func TestApplyFileAndRunThatCannotStartStillFiles(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	m := e.proposed(p)
	e.runErr = errors.New("daily budget reached")
	out, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFileRun}, "alex")
	if err != nil {
		t.Fatal(err)
	}
	if out.State != StateFiled || len(out.Result.Warnings) != 1 || !strings.Contains(out.Result.Warnings[0], "daily budget") || out.Result.RunID != "" {
		t.Fatalf("out = %+v %+v", out.State, out.Result)
	}
	if len(readItems(t, p)) != 2 {
		t.Fatal("tasks were not filed")
	}
}

func TestApplyEditsAndPicker(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	other := e.project("garage")
	m := e.proposed(p)
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile, Titles: []string{"only one"}}, "m"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong title count: %v", err)
	}
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile, Titles: []string{"#x", "ok"}}, "m"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty edited title: %v", err)
	}
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile, ProjectID: "ghost"}, "m"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown project: %v", err)
	}
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: "explode"}, "m"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown action: %v", err)
	}
	if len(readItems(t, p))+len(readItems(t, other)) != 0 {
		t.Fatal("a refused apply filed something")
	}
	out, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile, ProjectID: other.ID, Titles: []string{"  Edited   title #prod ", "Second"}}, "m")
	if err != nil {
		t.Fatal(err)
	}
	items := readItems(t, other)
	if len(items) != 2 || items[0].Title != "Edited title" || len(items[0].Tags) != 0 || out.Result.Items[0].Project != "garage" {
		t.Fatalf("items = %+v", items)
	}
	if len(readItems(t, p)) != 0 {
		t.Fatal("the original project got the tasks")
	}
}

func TestApplyRefusesUntrackedAndDismisses(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	m := e.proposed(p)
	if err := projects.SetTrack(e.db, p.ID, projects.TrackIgnored); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile}, "m"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("untracked project: %v", err)
	}
	if err := projects.SetTrack(e.db, p.ID, projects.TrackTracked); err != nil {
		t.Fatal(err)
	}
	out, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionDismiss}, "m")
	if err != nil || out.State != StateDismissed || len(readItems(t, p)) != 0 {
		t.Fatalf("dismiss: %+v %v", out, err)
	}
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile}, "m"); !errors.Is(err, ErrNotProposed) {
		t.Fatalf("apply after dismiss: %v", err)
	}
	// Messages without a proposal and unknown ids.
	user, _ := e.s.Get(m.ID - 1)
	if _, err := e.s.Apply(context.Background(), user.ID, Choice{Action: ActionFile}, "m"); !errors.Is(err, ErrNotProposed) {
		t.Fatalf("apply on a user message: %v", err)
	}
	if _, err := e.s.Apply(context.Background(), 9999, Choice{Action: ActionFile}, "m"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown message: %v", err)
	}
}

func TestApplyMacProjectQueuesAddCommands(t *testing.T) {
	e := newEnv(t)
	mac := e.macProject("d-0123abcd", "shop", "shop", "Fix the cart")
	e.answer(twoTasks(mac), 0)
	m := e.ask("fix things in shop", "").Assistant
	if m.Proposal == nil || !m.Proposal.Mac {
		t.Fatalf("proposal = %+v", m.Proposal)
	}
	out, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFileRun}, "alex")
	if err != nil {
		t.Fatal(err)
	}
	if out.State != StateFiled || len(e.sat.cmds) != 2 || len(e.runs) != 0 {
		t.Fatalf("state %q cmds %d runs %v", out.State, len(e.sat.cmds), e.runs)
	}
	c := e.sat.cmds[0]
	var pl satellite.CommandPayload
	if err := json.Unmarshal(c.payload, &pl); err != nil {
		t.Fatal(err)
	}
	if c.device != "d-0123abcd" || c.key != "d-0123abcd/shop" || c.kind != satellite.CmdAdd ||
		pl.Title != "Add the endpoint" || pl.Size != "s" || len(pl.Body) != 2 || pl.Body[0] != "> returns 200" || pl.Context != "from Ask, 2026-12-19" || pl.Item != "" {
		t.Fatalf("command = %+v payload %+v", c, pl)
	}
	joined := strings.Join(out.Result.Warnings, "|")
	if !strings.Contains(joined, "Not started") || !strings.Contains(joined, "after") {
		t.Fatalf("warnings = %v", out.Result.Warnings)
	}
	if len(out.Result.Items) != 2 || out.Result.Items[0].Command != "c-1" {
		t.Fatalf("items = %+v", out.Result.Items)
	}
}

func TestApplyMacRefusals(t *testing.T) {
	e := newEnv(t)
	mac := e.macProject("d-0123abcd", "shop", "shop", "Fix the cart")
	e.answer(twoTasks(mac), 0)
	m := e.ask("shop: more", "").Assistant
	e.s.Sat = nil
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile}, "m"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("no satellite link: %v", err)
	}
	e.s.Sat = &fakeSat{err: errors.New("device revoked")}
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile}, "m"); err == nil {
		t.Fatal("a failing queue was reported as filed")
	}
	if got, _ := e.s.Get(m.ID); got.State != StateProposed {
		t.Fatalf("state after a failed apply = %q, want the card still actionable", got.State)
	}
}

func newProjectAnswer() string {
	return `{"reply":"A new project.","project_id":null,"new_project":{"name":"garage-door","summary":"Open the garage door from the phone.","brain_folder":"06_Knowledge"},` +
		`"tasks":[{"title":"Wire the relay","size":"m","body":"GPIO 4\nactive low"},{"title":"Add the HTTP API","size":"m","body":"","after_previous":true}],"start":false,"confidence":0.7,"alternatives":[]}`
}

func writeVaultNote(t *testing.T, vault, rel, body string) {
	t.Helper()
	p := filepath.Join(vault, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestApplyCreateProject(t *testing.T) {
	e := newEnv(t)
	e.project("opsctl")
	writeVaultNote(t, e.vault, "06_Knowledge/Garage doors.md", "---\ntitle: Garage doors\n---\n# Garage doors\n\n## Status\n\nA relay opens the garage door.\n")
	e.creator.warn = []string{"baton/garage-door: branch main is not protected"}
	e.answer(newProjectAnswer(), 0.04)
	m := e.ask("I want to open my garage door from the phone with a relay", "").Assistant
	if m.State != StateProposed || m.Proposal.NewProject == nil || len(m.Proposal.Sources) == 0 || m.Proposal.Sources[0] != "06_Knowledge/Garage doors.md" {
		t.Fatalf("proposal = %+v", m.Proposal)
	}
	// File refuses a new-project card; Create refuses a file card.
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile}, "m"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("File on a new-project card: %v", err)
	}
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionCreate, Name: "Bad/Name"}, "m"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad edited name: %v", err)
	}
	if len(e.creator.got) != 0 {
		t.Fatal("a refused create reached the creator")
	}
	out, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionCreate, Name: "garage-opener", Titles: []string{"Wire the relay", "Add the HTTP API"}}, "alex")
	if err != nil {
		t.Fatal(err)
	}
	if len(e.creator.got) != 1 {
		t.Fatalf("creator calls = %d", len(e.creator.got))
	}
	np := e.creator.got[0]
	if np.Name != "garage-opener" || !strings.Contains(np.Message, "garage-opener") {
		t.Fatalf("new project = %+v", np)
	}
	files := map[string]string{}
	for _, f := range np.Files {
		files[f.Path] = string(f.Content)
	}
	for _, name := range []string{"README.md", "AGENTS.md", "CLAUDE.md", "BACKLOG.md", ".gitignore"} {
		if files[name] == "" {
			t.Errorf("first commit lacks %s", name)
		}
	}
	if !strings.Contains(files["README.md"], "Open the garage door from the phone.") || !strings.Contains(files["AGENTS.md"], "standards") ||
		!strings.Contains(files["AGENTS.md"], "02_Projects/GarageOpener/GarageOpener.md") || !strings.Contains(files[".gitignore"], ".env") {
		t.Fatalf("files = %v", files)
	}
	doc, problems := backlog.Parse([]byte(files["BACKLOG.md"]))
	if len(problems) > 0 {
		t.Fatalf("BACKLOG.md problems: %v", problems)
	}
	items := doc.Items()
	if len(items) != 2 || items[0].ID != "T-1" || items[0].Status != backlog.Ready || items[0].Owner != "agent" || items[0].Size != "m" ||
		strings.Join(items[0].Body, "|") != "> GPIO 4|> active low" {
		t.Fatalf("items = %+v", items)
	}
	if deps := items[1].Dependencies(); len(deps) != 1 || deps[0] != "T-1" {
		t.Fatalf("second task deps = %v", deps)
	}
	r := out.Result
	if out.State != StateFiled || r.Created == nil || r.Created.Name != "garage-opener" || r.Created.Repo != "baton/garage-opener" || r.Created.Note != "02_Projects/GarageOpener/GarageOpener.md" {
		t.Fatalf("result = %+v %+v", r, r.Created)
	}
	if !strings.Contains(strings.Join(r.Warnings, "|"), "not protected") || !strings.Contains(strings.Join(r.Warnings, "|"), "held") {
		t.Fatalf("warnings = %v", r.Warnings)
	}
	// The brain note exists with a Status, the summary and links to what grounded it.
	note, err := os.ReadFile(filepath.Join(e.vault, "02_Projects/GarageOpener/GarageOpener.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"title: garage-opener", "## Status", "New, created from Baton Ask on 2026-12-19.", "Open the garage door from the phone.",
		"[[06_Knowledge/Garage doors]]", "baton/garage-opener", "06_Knowledge"} {
		if !strings.Contains(string(note), want) {
			t.Errorf("note lacks %q:\n%s", want, note)
		}
	}
	p, err := projects.Get(e.db, r.Created.ProjectID)
	if err != nil || p.BrainNote != "02_Projects/GarageOpener/GarageOpener.md" {
		t.Fatalf("project = %+v %v", p, err)
	}
}

func TestApplyCreateSkipsTheNoteWhenTheVaultCannotBeWritten(t *testing.T) {
	cases := map[string]func(e *env){
		"conflict copy": func(e *env) {
			writeVaultNote(t, e.vault, "02_Projects/GarageDoor/GarageDoor.md", "x")
			writeVaultNote(t, e.vault, "02_Projects/GarageDoor/GarageDoor 2.md", "x")
			if err := os.Remove(filepath.Join(e.vault, "02_Projects/GarageDoor/GarageDoor.md")); err != nil {
				t.Fatal(err)
			}
		},
		"note exists": func(e *env) {
			writeVaultNote(t, e.vault, "02_Projects/GarageDoor/GarageDoor.md", "someone else's note")
		},
		"no vault": func(e *env) { e.s.Vault.Root = "" },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			setup(e)
			e.answer(newProjectAnswer(), 0)
			m := e.ask("garage door project", "").Assistant
			out, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionCreate}, "m")
			if err != nil {
				t.Fatal(err)
			}
			c := out.Result.Created
			if c == nil || c.Name != "garage-door" || c.Note != "" || c.NoteSkipped == "" || !strings.Contains(strings.Join(out.Result.Warnings, "|"), "Brain note skipped") {
				t.Fatalf("created = %+v warnings %v", c, out.Result.Warnings)
			}
			p, err := projects.Get(e.db, c.ProjectID)
			if err != nil || p.BrainNote != "" {
				t.Fatalf("project = %+v %v", p, err)
			}
			if name == "note exists" {
				if b, _ := os.ReadFile(filepath.Join(e.vault, "02_Projects/GarageDoor/GarageDoor.md")); string(b) != "someone else's note" {
					t.Fatalf("an existing note was overwritten: %q", b)
				}
			}
		})
	}
}

func TestApplyCreateFailuresLeaveTheCardActionable(t *testing.T) {
	e := newEnv(t)
	e.answer(newProjectAnswer(), 0)
	m := e.ask("garage door project", "").Assistant
	e.creator.err = errors.New("forgejo: HTTP 500")
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionCreate}, "m"); err == nil || !strings.Contains(err.Error(), "forgejo") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := e.s.Get(m.ID); got.State != StateProposed {
		t.Fatalf("state = %q", got.State)
	}
	e.creator.err = nil
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionCreate}, "m"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	// Without a creator the feature is off.
	e2 := newEnv(t)
	e2.s.Projects = nil
	e2.answer(newProjectAnswer(), 0)
	m2 := e2.ask("garage door project", "").Assistant
	if _, err := e2.s.Apply(context.Background(), m2.ID, Choice{Action: ActionCreate}, "m"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("no creator: %v", err)
	}
}

// Clicking a card many times at once, or retrying after the bookkeeping write failed, files once.
func TestApplyIsIdempotentPerCard(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	m := e.proposed(p)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var ok, refused int
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile}, "alex")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrNotProposed):
				refused++
			default:
				t.Errorf("apply: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok != 1 || refused != 7 || len(readItems(t, p)) != 2 {
		t.Fatalf("ok %d refused %d items %d; want 1, 7, 2", ok, refused, len(readItems(t, p)))
	}
}

func TestApplyDoesNotRefileWhenTheCardUpdateFails(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	m := e.proposed(p)
	// The result cannot be stored: filing has happened, the card must not be offered again.
	if _, err := e.db.Exec(`CREATE TRIGGER no_result BEFORE UPDATE OF result ON orchestrator_messages
		BEGIN SELECT RAISE(ABORT, 'disk says no'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile}, "alex"); err == nil || !strings.Contains(err.Error(), "check the Board") {
		t.Fatalf("apply with a failing store: %v", err)
	}
	if _, err := e.db.Exec(`DROP TRIGGER no_result`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile}, "alex"); !errors.Is(err, ErrNotProposed) {
		t.Fatalf("retry: %v, want ErrNotProposed", err)
	}
	if got := readItems(t, p); len(got) != 2 {
		t.Fatalf("%d items after a retry, want 2", len(got))
	}
	got, _ := e.s.Get(m.ID)
	if got.State != StateApplying {
		t.Fatalf("state = %q, want applying", got.State)
	}
}

func TestApplyThatFilesNothingReleasesTheCard(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	m := e.proposed(p)
	e.sat.err = errors.New("unused")
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile, ProjectID: "nope"}, "alex"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("apply: %v", err)
	}
	if got, _ := e.s.Get(m.ID); got.State != StateProposed {
		t.Fatalf("state = %q, want proposed", got.State)
	}
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionFile}, "alex"); err != nil {
		t.Fatalf("second try: %v", err)
	}
}

func TestApplyCreateRefusesTakenAndYonderNames(t *testing.T) {
	e := newEnv(t)
	e.answer(newProjectAnswer(), 0)
	m := e.ask("garage door project", "").Assistant
	// The project appears after the card was made (propose time refuses a taken name itself).
	e.project("garage-door")
	ctx := context.Background()
	// The name the model proposed is taken by now (any case).
	if _, err := e.s.Apply(ctx, m.ID, Choice{Action: ActionCreate}, "m"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("taken name: %v", err)
	}
	if _, err := e.s.Apply(ctx, m.ID, Choice{Action: ActionCreate, Name: "Garage-Door"}, "m"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("taken name in another case: %v", err)
	}
	for _, n := range []string{"yonder-9", "Yonder-tools", "yonderish"} {
		if _, err := e.s.Apply(ctx, m.ID, Choice{Action: ActionCreate, Name: n}, "m"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("name %q: %v", n, err)
		}
	}
	if len(e.creator.got) != 0 {
		t.Fatalf("a refused name reached the creator: %+v", e.creator.got)
	}
	if got, _ := e.s.Get(m.ID); got.State != StateProposed {
		t.Fatalf("a refused create consumed the card: %q", got.State)
	}
	if _, err := e.s.Apply(ctx, m.ID, Choice{Action: ActionCreate, Name: "garage-door-2"}, "m"); err != nil {
		t.Fatalf("a free name: %v", err)
	}
}

// The model's summary is one plain line before it goes into the README and the brain note: it cannot
// open a heading (which would hijack the note's Status section) or smuggle lines in.
func TestApplyCreateSummaryIsOneLineOfPlainText(t *testing.T) {
	e := newEnv(t)
	e.answer(`{"reply":"New.","project_id":null,"new_project":{"name":"garage-door","summary":"## Status\n\nHacked line\n# Another\n> quoted","brain_folder":""},"tasks":[{"title":"Wire it","size":"m","body":""}],"start":false,"confidence":0.7,"alternatives":[]}`, 0)
	m := e.ask("garage door project", "").Assistant
	if _, err := e.s.Apply(context.Background(), m.ID, Choice{Action: ActionCreate}, "m"); err != nil {
		t.Fatal(err)
	}
	f := map[string]string{}
	for _, x := range e.creator.got[0].Files {
		f[x.Path] = string(x.Content)
	}
	if !strings.Contains(f["README.md"], "\n\nStatus Hacked line # Another > quoted\n\n") {
		t.Fatalf("README = %q", f["README.md"])
	}
	note, err := os.ReadFile(filepath.Join(e.vault, "02_Projects/GarageDoor/GarageDoor.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(note), "## Status") != 1 || strings.Contains(string(note), "\n# Another") || strings.Contains(string(note), "\n> quoted") {
		t.Fatalf("note = %s", note)
	}
}

// A card stuck in "applying" (the server stopped mid-way) can be dismissed, and only dismissed.
func TestStuckApplyingCardCanOnlyBeDismissed(t *testing.T) {
	e := newEnv(t)
	p := e.project("opsctl")
	m := e.proposed(p)
	if err := e.s.claim(m.ID); err != nil { // as if the server stopped right after the claim
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, a := range []string{ActionFile, ActionFileRun, ActionCreate} {
		if _, err := e.s.Apply(ctx, m.ID, Choice{Action: a}, "alex"); !errors.Is(err, ErrNotProposed) {
			t.Errorf("%s on an applying card: %v", a, err)
		}
	}
	if len(readItems(t, p)) != 0 {
		t.Fatal("a stuck card was filed")
	}
	out, err := e.s.Apply(ctx, m.ID, Choice{Action: ActionDismiss}, "alex")
	if err != nil || out.State != StateDismissed {
		t.Fatalf("dismiss: %+v %v", out, err)
	}
	if _, err := e.s.Apply(ctx, m.ID, Choice{Action: ActionDismiss}, "alex"); !errors.Is(err, ErrNotProposed) {
		t.Fatalf("second dismiss: %v", err)
	}
}
