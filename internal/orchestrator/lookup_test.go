package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/projects"
)

const plainReply = `{"reply":%q,"project_id":null,"new_project":null,"tasks":[],"start":false,"confidence":0.9,"alternatives":[]}`

func lookupAnswer(reply, kind, query string) string {
	return fmt.Sprintf(`{"reply":%q,"project_id":null,"new_project":null,"tasks":[],"start":false,"confidence":0.5,"alternatives":[],"lookup":{"kind":%q,"query":%q}}`, reply, kind, query)
}

// untracked registers a project Baton discovered but does not track.
func (e *env) untracked(name, profile string, track int) projects.Project {
	e.t.Helper()
	dir := filepath.Join(e.s.Cfg.Server.ReposDir, "found", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	p := projects.Project{ID: projects.ID(dir), Path: dir, Name: name, Profile: profile, Git: true}
	if _, err := projects.Sync(e.db, []projects.Project{p}); err != nil {
		e.t.Fatal(err)
	}
	if err := projects.SetTrack(e.db, p.ID, track); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *env) tg(text string) Exchange {
	e.t.Helper()
	x, err := e.s.ProposeIn(context.Background(), e.s.TelegramChannel("Date: today."), text, "")
	if err != nil {
		e.t.Fatal(err)
	}
	return x
}

// TestLookupFindsEmber is the regression for a "find <part of a name>" request that was answered "I
// can't search here". A projects lookup now finds tracked, untracked and Mac projects by part of
// the name; a Yonder project is never named on Telegram.
func TestLookupFindsEmber(t *testing.T) {
	e := newEnv(t)
	e.project("home-app")
	e.untracked("ember-lab", "private", projects.TrackNew)
	e.untracked("gpu_ember", "yonder", projects.TrackNew)
	e.macProject("dev1", "loc1", "embers", "polish")

	e.answer(lookupAnswer("Nevím, podívám se.", "projects", "ember"), 0.01)
	e.answer(fmt.Sprintf(plainReply, "ember-lab není sledovaný; embers je na Macu."), 0.02)
	x := e.tg("find ember")
	if e.agent.calls() != 2 {
		t.Fatalf("calls = %d", e.agent.calls())
	}
	second := e.agent.last()
	res := second[strings.Index(second, "Result of your lookup (projects: ember)"):]
	for _, want := range []string{"ember-lab", "not tracked (new)", "embers", "Mac"} {
		if !strings.Contains(res, want) {
			t.Errorf("lookup result lacks %q:\n%s", want, res)
		}
	}
	if strings.Contains(strings.ToLower(second), "gpu_ember") {
		t.Fatal("a Yonder project reached the Telegram prompt")
	}
	if !strings.Contains(second, "lookup and investigate must be null") || strings.Contains(second, `{"kind":"projects","query":"ember"} finds`) {
		t.Error("the second prompt still offers a lookup")
	}
	if x.Assistant.Text != "ember-lab není sledovaný; embers je na Macu." || x.Assistant.CostUSD != 0.03 {
		t.Fatalf("assistant %q cost %v", x.Assistant.Text, x.Assistant.CostUSD)
	}
	if spent, _ := e.s.SpentToday(); spent != 0.03 {
		t.Fatalf("spent %v", spent)
	}

	// A Yonder-only match reads exactly like no match.
	yonder := e.s.lookupProjects(TelegramChannelForTest(), Channel{Short: true, Pol: testPol}.known(mustCat(t, e)), "gpu")
	none := e.s.lookupProjects(TelegramChannelForTest(), Channel{Short: true, Pol: testPol}.known(mustCat(t, e)), "zzz")
	if strings.ReplaceAll(yonder, "gpu", "zzz") != none {
		t.Fatalf("a Yonder match differs from no match: %q vs %q", yonder, none)
	}
	// The browser may see it.
	if web := e.s.lookupProjects(WebChannel, mustCat(t, e), "gpu"); !strings.Contains(web, "gpu_ember") {
		t.Fatalf("browser lookup = %q", web)
	}
}

// TelegramChannelForTest is a Telegram channel without facts.
func TelegramChannelForTest() Channel { return Channel{Name: "telegram", Short: true, Pol: testPol} }

func mustCat(t *testing.T, e *env) *Catalogue {
	t.Helper()
	c, err := e.s.Catalogue()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestLookupItemsRunsBrain(t *testing.T) {
	e := newEnv(t)
	p := e.project("baton", "Show the final message")
	if err := backlog.OpenStore(p.Path).Update(func(d *backlog.Document) error {
		it := d.Find("T-1")
		it.Notes = append(it.Notes, backlog.Note{Key: "Feedback", Text: "missing the message and why it failed"},
			backlog.Note{Key: "Yonder-ticket", Text: "x"})
		it.Tags = append(it.Tags, "yonder-sync")
		d.Add(backlog.Item{Kind: backlog.KindTask, Title: "Yonder importer", Status: backlog.Ready})
		d.Add(backlog.Item{Kind: backlog.KindTask, Title: "old work", Status: backlog.Done})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, ended, usd, reason, summary)
		VALUES ('r-1', ?, 'T-1', 'claude', 'sonnet', 's', 'b', 'main', 'w', 'review', ?, ?, 0.3, '', 'Added the MCP connector card.')`,
		p.ID, e.now.Add(-time.Hour).Unix(), e.now.Unix()); err != nil {
		t.Fatal(err)
	}
	writeVaultNote(t, e.vault, "02_Projects/Baton/Connectors.md", "# Connectors\n\n## Status\n\nMCP connectors planned.\n")

	tg := TelegramChannelForTest()
	known := Channel{Short: true, Pol: testPol}.known(mustCat(t, e))
	items := e.s.lookupItems(tg, known, "Baton")
	for _, want := range []string{"[Ready] T-1 Show the final message", "Feedback: missing the message", "(hidden)", "(1 done items not listed)"} {
		if !strings.Contains(items, want) {
			t.Errorf("items lack %q:\n%s", want, items)
		}
	}
	if strings.Contains(strings.ToLower(items), "yonder") {
		t.Errorf("Yonder (title, tag or note key) on Telegram:\n%s", items)
	}
	runs := e.s.lookupRuns(tg, known, "baton")
	if !strings.Contains(runs, "baton T-1: review") || !strings.Contains(runs, "Added the MCP connector card.") {
		t.Errorf("runs = %q", runs)
	}
	if all := e.s.lookupRuns(tg, known, ""); all != runs {
		t.Errorf("all runs = %q", all)
	}
	if got := e.s.lookupRuns(tg, known, "ghost"); !strings.HasPrefix(got, "No project named") {
		t.Errorf("unknown project: %q", got)
	}
	if brain := e.s.lookupBrain(tg, "connectors"); !strings.Contains(brain, "02_Projects/Baton/Connectors.md") {
		t.Errorf("brain = %q", brain)
	}
	if len(e.s.lookup(tg, decideCtx{full: known}, Lookup{Kind: LookupItems, Query: "baton"})) > MaxLookupChars {
		t.Error("lookup not bounded")
	}
}

// A second lookup is not run, and with no room in the cap the first reply stands.
func TestLookupBounds(t *testing.T) {
	t.Run("one lookup per message", func(t *testing.T) {
		e := newEnv(t)
		e.project("garage")
		e.answer(lookupAnswer("first", "runs", ""), 0.01)
		e.answer(lookupAnswer("second", "runs", ""), 0.01)
		e.answer(fmt.Sprintf(plainReply, "third"), 0.01)
		x := e.ask("what ran today?", "")
		if e.agent.calls() != 2 || x.Assistant.Text != "second" {
			t.Fatalf("calls %d reply %q", e.agent.calls(), x.Assistant.Text)
		}
	})
	t.Run("no room in the cap", func(t *testing.T) {
		e := newEnv(t)
		e.project("garage")
		e.s.Cfg.Orchestrator.DailyUSD = e.s.Cfg.Orchestrator.PerMessageUSD
		e.answer(lookupAnswer("I do not know without looking.", "runs", ""), 0.01)
		x := e.ask("what ran today?", "")
		if e.agent.calls() != 1 || x.Assistant.Text != "I do not know without looking." {
			t.Fatalf("calls %d reply %q", e.agent.calls(), x.Assistant.Text)
		}
	})
	t.Run("a bad lookup is retried with a hint", func(t *testing.T) {
		e := newEnv(t)
		e.project("garage")
		e.answer(lookupAnswer("x", "shell", "rm -rf /"), 0.01)
		e.answer(fmt.Sprintf(plainReply, "ok"), 0.01)
		x := e.ask("hello", "")
		if x.Assistant.Text != "ok" || !strings.Contains(e.agent.last(), "lookup kind") {
			t.Fatalf("reply %q", x.Assistant.Text)
		}
	})
}

// TestUnusableFollowUpAsksPrecisely is the regression for short follow-ups such as "přidej ji" or "přidej
// projekt Baton" that were answered "I could not understand that, try rephrasing.": the reply now asks
// for what was missing and names the project the conversation is about, in its language.
func TestUnusableFollowUpAsksPrecisely(t *testing.T) {
	e := newEnv(t)
	e.project("baton", "Show the final message")
	e.answer(fmt.Sprintf(plainReply, "Projekt baton má 1 otevřenou položku."), 0.01)
	e.tg("jak je na tom projekt baton?")
	e.answer("To nevím.", 0.01)
	e.answer("Opravdu nevím.", 0.01)
	x := e.tg("přidej ho")
	want := "Nepoznal jsem, co s tím udělat. Jde o baton? Napiš, co se má udělat, třeba \"baton: <úkol>\", nebo /add baton: <název>."
	if x.Assistant.Text != want {
		t.Fatalf("reply %q", x.Assistant.Text)
	}
	// The earlier turns, Baton's included, reach the prompt so "ho" and "this feature" can refer back.
	if p := e.agent.prompts[1]; !strings.Contains(p, "assistant: Projekt baton má 1 otevřenou položku.") {
		t.Fatalf("history lacks the assistant turn:\n%s", p)
	}
}

func TestEarlierTurnsReachThePrompt(t *testing.T) {
	e := newEnv(t)
	e.project("garage")
	for i := range 5 {
		e.answer(fmt.Sprintf(plainReply, fmt.Sprintf("answer %d", i)), 0.001)
		e.tg(fmt.Sprintf("message %d", i))
	}
	e.answer(fmt.Sprintf(plainReply, "ok"), 0.001)
	e.tg("this feature")
	p := e.agent.last()
	for _, want := range []string{"user: message 0", "assistant: answer 0", "user: message 4"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
}
