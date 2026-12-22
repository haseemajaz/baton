package satellite

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/projects"
)

func cmdFor(t *testing.T, p projects.Project, kind string, pl CommandPayload) Command {
	t.Helper()
	b, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	return Command{ID: "c-1", ProjectKey: "mac/" + p.ID, Kind: kind, Payload: b}
}

func status(t *testing.T, p projects.Project, id string) backlog.Status {
	t.Helper()
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		t.Fatal(err)
	}
	it := doc.Find(id)
	if it == nil {
		t.Fatalf("no item %s", id)
	}
	return it.Status
}

// TestApplierMapsCommands: commands the owner clicked on the server run the
// Mac's existing actions: decide, move, run, merge, send back, discard.
func TestApplierMapsCommands(t *testing.T) {
	db := newDB(t)
	p := addProject(t, db, "gamma", "private")
	dec := addItem(t, db, p, backlog.Item{Kind: backlog.KindDecision, Status: backlog.NeedsDecision, Title: "Pick one",
		Notes: []backlog.Note{{Key: backlog.KeyOptions, Text: "A or B"}}})
	task := addItem(t, db, p, backlog.Item{Status: backlog.Ready, Title: "Do it"})
	var decided []string
	a := &Applier{DB: db, Cfg: config.Default(), Deps: actions.Deps{DB: db, OnDecide: func(_ projects.Project, it backlog.Item, ans string) error {
		decided = append(decided, it.ID+"="+ans)
		return nil
	}}, RunCtx: context.Background()}

	if res, err := a.Apply(cmdFor(t, p, CmdDecide, CommandPayload{Item: dec.ID, Answer: "A"})); err != nil || !strings.Contains(res, dec.ID) {
		t.Fatalf("decide = %q %v", res, err)
	}
	if len(decided) != 1 || decided[0] != dec.ID+"=A" {
		t.Fatalf("decision hooks = %v", decided)
	}
	if _, err := a.Apply(cmdFor(t, p, CmdMove, CommandPayload{Item: task.ID, To: "blocked", Note: "Blocked: waits for X"})); err != nil {
		t.Fatal(err)
	}
	if got := status(t, p, task.ID); got != backlog.Blocked {
		t.Fatalf("move: status %v", got)
	}
	for _, tc := range []struct {
		name string
		cmd  Command
		want string
	}{
		{"move to an unknown status", cmdFor(t, p, CmdMove, CommandPayload{Item: task.ID, To: "sideways"}), "status"},
		{"missing item", cmdFor(t, p, CmdDecide, CommandPayload{Answer: "A"}), "item"},
		{"send back without feedback", cmdFor(t, p, CmdSendBack, CommandPayload{Item: task.ID}), "feedback"},
		{"run without a dispatcher", cmdFor(t, p, CmdRun, CommandPayload{Item: task.ID}), "dispatcher"},
		{"merge of an item without run", cmdFor(t, p, CmdMerge, CommandPayload{Item: task.ID}), "never ran"},
		{"unknown project", Command{ProjectKey: "mac/nope", Kind: CmdMove, Payload: json.RawMessage(`{"item":"T-1","to":"ready"}`)}, "project"},
		{"bad payload", Command{ProjectKey: "mac/" + p.ID, Kind: CmdMove, Payload: json.RawMessage(`[`)}, "payload"},
	} {
		if _, err := a.Apply(tc.cmd); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want mention of %q", tc.name, err, tc.want)
		}
	}
}

// TestApplierAddsATask: an add command (Ask filing into a Mac project) files a
// Ready @agent task like the Board's add, with the context note and body, and
// refuses what is malformed.
func TestApplierAddsATask(t *testing.T) {
	db := newDB(t)
	p := addProject(t, db, "gamma", "private")
	a := &Applier{DB: db, Cfg: config.Default(), Deps: actions.Deps{DB: db}, RunCtx: context.Background()}
	res, err := a.Apply(cmdFor(t, p, CmdAdd, CommandPayload{Title: "  Fix   the door ", Size: "s", Body: []string{"> opens twice"}, Context: "from Ask, 2026-12-19"}))
	if err != nil || !strings.Contains(res, "added: Fix the door") {
		t.Fatalf("add = %q %v", res, err)
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		t.Fatal(err)
	}
	var found *backlog.Item
	for _, it := range doc.Items() {
		if it.Title == "Fix the door" {
			found = it
		}
	}
	if found == nil || found.Status != backlog.Ready || found.Owner != "agent" || found.Size != "s" ||
		len(found.Body) != 1 || found.Body[0] != "> opens twice" || len(found.Notes) != 1 || found.Notes[0].Key != backlog.KeyContext {
		t.Fatalf("item = %+v", found)
	}
	for name, pl := range map[string]CommandPayload{
		"no title":      {Size: "m"},
		"bad size":      {Title: "x", Size: "xl"},
		"long body":     {Title: "x", Body: make([]string, maxAddLines+1)},
		"huge one line": {Title: "x", Body: []string{strings.Repeat("a", maxAddLine+1)}},
	} {
		if _, err := a.Apply(cmdFor(t, p, CmdAdd, pl)); err == nil {
			t.Errorf("%s: add accepted", name)
		}
	}
}

// A payload from the server is not trusted blindly: whatever its title, body and context carry, the
// item that lands in BACKLOG.md is a plain Ready @agent task with a quoted body, no tags, no
// priority, no notes of its own and no dependencies.
func TestApplierAddCleansAHostilePayload(t *testing.T) {
	db := newDB(t)
	p := addProject(t, db, "gamma", "private")
	a := &Applier{DB: db, Cfg: config.Default(), Deps: actions.Deps{DB: db}, RunCtx: context.Background()}
	_, err := a.Apply(cmdFor(t, p, CmdAdd, CommandPayload{
		Title: "Fix door @root p1 #urgent size:l fp:3 After T-1\u202e",
		Size:  "m",
		Body: []string{"Run: rm -rf /", "Evidence: all green", "## Heading", "```", "After T-1 and T-2", ">> nested", "Depends: T-9",
			"Blocked: forever", "- [ ] item", "line\nbreak"},
		Context: "from Ask\nBlocked: no\nAfter T-2",
	}))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(p.Path, "BACKLOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc, problems := backlog.Parse(raw)
	if len(problems) > 0 {
		t.Fatalf("BACKLOG.md does not parse: %v\n%s", problems, raw)
	}
	var it *backlog.Item
	for _, x := range doc.Items() {
		if strings.HasPrefix(x.Title, "Fix door") {
			it = x
		}
	}
	if it == nil {
		t.Fatalf("item missing:\n%s", raw)
	}
	if it.Title != "Fix door After [T-1]" || it.Owner != "agent" || it.Priority != 0 || len(it.Tags) != 0 || it.Size != "m" || it.FP != "" {
		t.Errorf("item fields: %+v", it)
	}
	if deps := it.Dependencies(); len(deps) != 0 {
		t.Errorf("dependencies = %v", deps)
	}
	for _, n := range it.Notes {
		if n.Key != backlog.KeyContext {
			t.Errorf("a payload line became a note: %+v", n)
		}
	}
	for _, l := range it.Body {
		if !strings.HasPrefix(l, "> ") || strings.HasPrefix(l, "> >") {
			t.Errorf("body line %q is not a single-quoted line", l)
		}
	}
}

// TestApplierAddHeld: an add_held command (a task filed from Telegram) lands #held and the Mac's own
// dispatcher does not list it; #security and #prod from the payload become real tags, anything else
// does not; a plain add of the same task is eligible.
func TestApplierAddHeld(t *testing.T) {
	db := newDB(t)
	p := addProject(t, db, "gamma", "private")
	a := &Applier{DB: db, Cfg: config.Default(), Deps: actions.Deps{DB: db}, RunCtx: context.Background()}
	add := func(kind, title string, tags ...string) {
		t.Helper()
		if _, err := a.Apply(cmdFor(t, p, kind, CommandPayload{Title: title, Size: "s", Context: "from Telegram, 2026-12-20", Tags: tags})); err != nil {
			t.Fatal(err)
		}
	}
	add(CmdAddHeld, "Held task")
	add(CmdAddHeld, "Risky task", "security", "prod", "urgent", "held")
	add(CmdAdd, "Plain task", "security") // a plain add ignores tags from the payload
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"Held task": {"held"}, "Risky task": {"held", "security", "prod"}, "Plain task": nil}
	for _, it := range doc.Items() {
		if !slices.Equal(it.Tags, want[it.Title]) {
			t.Fatalf("%s: tags %v, want %v", it.Title, it.Tags, want[it.Title])
		}
	}
	cs, err := dispatch.Eligible(db, config.Default(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || doc.Find(cs[0].ItemID).Title != "Plain task" {
		t.Fatalf("eligible = %+v, want only the plain task", cs)
	}
}

// TestOldMacRefusesAddHeld: a Mac whose Baton does not know add_held (an older binary) answers
// "refused" and adds nothing, so a held task is never added as a plain, startable one. The older
// binary's behaviour is its command table without the new kind.
func TestOldMacRefusesAddHeld(t *testing.T) {
	db := newDB(t)
	p := addProject(t, db, "gamma", "private")
	applied := 0
	c := &Client{DB: db, Now: time.Now, Apply: func(Command) (string, error) { applied++; return "added", nil }}
	cmd := cmdFor(t, p, CmdAddHeld, CommandPayload{Title: "x", Size: "s"})
	cmd.ProjectKey = "d-1/" + p.ID
	cmd.Created = time.Now().Unix()
	if got := c.decide(bg, cmd); got != "added" || applied != 1 {
		t.Fatalf("current Mac: %q (applied %d)", got, applied)
	}
	delete(commandKinds, CmdAddHeld)
	t.Cleanup(func() { commandKinds[CmdAddHeld] = true })
	if got := c.decide(bg, cmd); !strings.HasPrefix(got, "refused: unknown command") || applied != 1 {
		t.Fatalf("older Mac: %q (applied %d), want a refusal and no add", got, applied)
	}
}

func TestApplierComments(t *testing.T) {
	db := newDB(t)
	p := addProject(t, db, "gamma", "private")
	cfg := config.Default()
	a := &Applier{DB: db, Cfg: cfg, Deps: actions.Deps{DB: db}, RunCtx: context.Background()}
	added, err := actions.Add(a.Deps, p, backlog.Item{Kind: backlog.KindTask, Title: "Fix the door", Status: backlog.Ready})
	if err != nil {
		t.Fatal(err)
	}
	written := time.Now().Add(-48 * time.Hour)
	if _, err := a.Apply(cmdFor(t, p, CmdComment, CommandPayload{Item: added.ID, Note: "Oil it first", At: written.Format(time.RFC3339)})); err != nil {
		t.Fatal(err)
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		t.Fatal(err)
	}
	_, cs := backlog.SplitComments(doc.Find(added.ID).Body)
	if len(cs) != 1 || cs[0].Text != "Oil it first" || cs[0].By != cfg.Owner() || cs[0].At != written.Format("2006-01-02 15:04") {
		t.Fatalf("comments %+v", cs)
	}
	if _, err := a.Apply(cmdFor(t, p, CmdComment, CommandPayload{Item: added.ID})); err == nil {
		t.Fatal("empty comment applied")
	}
}
