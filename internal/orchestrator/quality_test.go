package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"baton/internal/projects"
)

// Invented messages in the shapes that a reply once misread.
const (
	msgWorkThrough = "Zkus postupně projít všechny rozpracované úkoly. Nezapomeň, že můžeš otevřít i další úkoly"
	msgAddHim      = "přidej ji"
	msgAddBaton    = "přidej projekt Baton"
	msgGarden      = "Garden House"
	msgBrain       = "Zkus se podívat do Brainu"
)

func TestDetectLang(t *testing.T) {
	for _, c := range []struct {
		in   string
		want Lang
	}{
		{msgWorkThrough, LangCS},
		{msgAddHim, LangCS},
		{msgAddBaton, LangCS},
		{msgBrain, LangCS},
		{"pridej ukol do garage", LangCS}, // no diacritics, Czech words
		{"prosim te, jak to dopadlo", LangCS},
		{msgGarden, LangEN},
		{"add a status endpoint to the server", LangEN},
		{"please start the first task", LangEN},
		{"", LangEN},
		{"T-12 pro tip", LangEN}, // "pro" alone is not Czech
	} {
		if got := DetectLang(c.in); got != c.want {
			t.Errorf("DetectLang(%q) = %s, want %s", c.in, got, c.want)
		}
	}
	if DetectLang("hello", "ahoj") != LangCS || DetectLang("hello", "world") != LangEN {
		t.Error("DetectLang over several texts")
	}
	if LangCS.Tr("en", "cs") != "cs" || LangEN.Tr("en", "cs") != "en" || LangCS.Tr("en", "") != "en" {
		t.Error("Tr")
	}
}

func TestCleanAliases(t *testing.T) {
	for _, c := range []struct {
		name   string
		titles []string
		pname  string
		want   []string
	}{
		{"plain", []string{"Garden House"}, "cabin-notes", []string{"Garden House"}},
		{"the name itself is no alias", []string{"Garage-Door", "garage door"}, "garage-door", []string{"garage door"}},
		{"duplicates ignoring case and diacritics", []string{"Gardén House", "garden house"}, "x-project", []string{"Gardén House"}},
		{"markdown stripped", []string{"[Baton](https://x.y) **orchestrator**"}, "baton-x", []string{"Baton orchestrator"}},
		{"badge and html dropped", []string{"![build](https://ci/b.svg) Garden House <sup>beta</sup>"}, "hv", []string{"Garden House beta"}},
		{"too long, the part before the dash stays", []string{"Garden House - the home vault of everything"}, "hv", []string{"Garden House"}},
		{"short and the part before a colon", []string{"Garden House: home"}, "hv", []string{"Garden House: home", "Garden House"}},
		{"yonder dropped", []string{"Yonder asset sync", "Asset sync"}, "as", []string{"Asset sync"}},
		{"too long dropped", []string{strings.Repeat("a", 41)}, "x-y", nil},
		{"too short dropped", []string{"ab"}, "x-y", nil},
		{"a link dropped", []string{"see https://example.com/x"}, "x-y", nil},
	} {
		if got := cleanAliases(testPol, c.titles, c.pname, "id-"+c.pname); strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	// No more than maxAliases.
	var many []string
	for i := 0; i < 10; i++ {
		many = append(many, fmt.Sprintf("Name number %d", i))
	}
	if got := cleanAliases(testPol, many, "x", "y"); len(got) != maxAliases {
		t.Errorf("%d aliases, want %d", len(got), maxAliases)
	}
}

// houseVault registers the project cabin-notes whose README and brain note call it "Garden House".
func (e *env) houseVault() projects.Project {
	e.t.Helper()
	p := e.project("cabin-notes", "Fix the roof")
	readme := "# Garden House\n\nHome notes.\n\n```\n# not a heading\n```\n"
	if err := os.WriteFile(filepath.Join(p.Path, "README.md"), []byte(readme), 0o644); err != nil {
		e.t.Fatal(err)
	}
	writeVaultNote(e.t, e.vault, "02_Projects/Home/Garden_House.md", "---\ntitle: Garden House home\n---\n# Garden House home\n\n## Status\n\nRoof planning.\n")
	if err := projects.SetBrainNote(e.db, p.ID, "02_Projects/Home/Garden_House.md"); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func TestCatalogueCarriesAliasesAndByNameFindsThem(t *testing.T) {
	e := newEnv(t)
	p := e.houseVault()
	e.project("other")
	cat, err := e.s.Catalogue()
	if err != nil {
		t.Fatal(err)
	}
	got, ok := cat.Get(p.ID)
	if !ok || strings.Join(got.Aliases, "|") != "Garden House home|Garden House" {
		t.Fatalf("aliases = %v", got.Aliases)
	}
	for _, name := range []string{"cabin-notes", "CABIN-NOTES", "Garden House", "garden house", "Gardén House", "  GARDEN HOUSE home ", p.ID} {
		if e, ok := cat.ByName(name); !ok || e.ID != p.ID {
			t.Errorf("ByName(%q) = %v %v", name, e.Name, ok)
		}
	}
	for _, name := range []string{"", "Garden", "house", "other house"} {
		if _, ok := cat.ByName(name); ok {
			t.Errorf("ByName(%q) matched", name)
		}
	}
	// An alias two projects share names neither; a real name still wins over an alias.
	ent := func(id, name string, al ...string) Entry { return Entry{ID: id, Name: name, Aliases: al} }
	c := newCatalogue([]Entry{ent("1", "alpha", "Shared"), ent("2", "beta", "Shared"), ent("3", "Shared")})
	if e, ok := c.ByName("shared"); !ok || e.ID != "3" {
		t.Errorf("name over alias: %v %v", e.ID, ok)
	}
	c = newCatalogue([]Entry{ent("1", "alpha", "Shared"), ent("2", "beta", "Shared")})
	if _, ok := c.ByName("SHARED"); ok {
		t.Error("an ambiguous alias matched")
	}
	// The rendered catalogue shows them.
	if txt := catalogueText(cat, 5000); !strings.Contains(txt, "aka: Garden House home; Garden House") {
		t.Fatalf("catalogue text:\n%s", txt)
	}
	// A README title that mentions Yonder is never an alias.
	if err := os.WriteFile(filepath.Join(p.Path, "README.md"), []byte("# Yonder house\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cat, _ = e.s.Catalogue()
	got, _ = cat.Get(p.ID)
	for _, a := range got.Aliases {
		if testPol.Mentions(a) {
			t.Fatalf("alias %q", a)
		}
	}
}

func TestReadmeTitleIgnoresSymlinksAndCodeFences(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	if got := e.s.readmeTitle(dir); got != "" {
		t.Fatalf("no README: %q", got)
	}
	secret := filepath.Join(t.TempDir(), "secret.md")
	_ = os.WriteFile(secret, []byte("# Leaked\n"), 0o644)
	if err := os.Symlink(secret, filepath.Join(dir, "README.md")); err != nil {
		t.Fatal(err)
	}
	if got := e.s.readmeTitle(dir); got != "" {
		t.Fatalf("symlinked README read: %q", got)
	}
	dir2 := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir2, "README.md"), []byte("---\ntitle: x\n---\n```\n# in a fence\n```\n## not h1\n# Real Title #\n"), 0o644)
	if got := e.s.readmeTitle(dir2); got != "Real Title" {
		t.Fatalf("title = %q", got)
	}
}

func (e *env) telegram() Channel { return e.s.TelegramChannel("facts") }

func (e *env) askTelegram(text string) Exchange {
	e.t.Helper()
	x, err := e.s.ProposeIn(context.Background(), e.telegram(), text, "")
	if err != nil {
		e.t.Fatal(err)
	}
	return x
}

// The model names "baton", a private project on the Mac: Telegram offers it (T-43), so the answer
// stands as a proposal for the Mac project; naming it as a new project is the existing-name error.
func TestTelegramFixtureProjectOnTheMac(t *testing.T) {
	for _, msg := range []string{msgWorkThrough, msgAddHim, msgAddBaton} {
		e := newEnv(t)
		e.project("garage")
		mid := e.macProject("d-0123abcd", "mac1", "baton", "mac item")
		e.answer(fmt.Sprintf(`{"reply":"Hotovo.","project_id":%q,"new_project":null,"tasks":[{"title":"X","size":"m","body":"","after_previous":false}],"start":false,"confidence":0.8,"alternatives":[]}`, mid), 0.02)
		x := e.askTelegram(msg)
		pr := x.Assistant.Proposal
		if pr == nil || !pr.Mac || pr.Project != "baton" || e.agent.calls() != 1 {
			t.Fatalf("%q: proposal %+v calls %d", msg, x.Assistant, e.agent.calls())
		}
		e = newEnv(t)
		e.project("garage")
		e.macProject("d-0123abcd", "mac1", "baton", "mac item")
		ans := `{"reply":"Vytvořím.","project_id":null,"new_project":{"name":"baton","summary":"Baton"},"tasks":[{"title":"X","size":"m","body":"","after_previous":false}],"start":false,"confidence":0.8,"alternatives":[]}`
		e.answer(ans, 0.02)
		e.answer(ans, 0.02)
		x = e.askTelegram(msg)
		if x.Assistant.Proposal != nil || !strings.Contains(x.Assistant.Text, "už existuje") {
			t.Fatalf("%q: reply %q", msg, x.Assistant.Text)
		}
	}
}

func TestBadOutputRetriesOnceThenSaysWhy(t *testing.T) {
	const good = `{"reply":"Zapisuji.","project_id":"%s","new_project":null,"tasks":[{"title":"Oprava","size":"m","body":"","after_previous":false}],"start":false,"confidence":0.9,"alternatives":[]}`
	t.Run("the retry succeeds", func(t *testing.T) {
		e := newEnv(t)
		p := e.project("garage")
		e.answer(`{"reply":"x","project_id":"ghost-id","new_project":null,"tasks":[],"start":false}`, 0.03)
		e.answer(fmt.Sprintf(good, p.ID), 0.04)
		x := e.ask("oprav garáž", "")
		if x.Assistant.Proposal == nil || x.Assistant.Proposal.ProjectID != p.ID || x.Assistant.State != StateProposed {
			t.Fatalf("assistant %+v", x.Assistant)
		}
		if e.agent.calls() != 2 || x.Assistant.CostUSD != 0.07 {
			t.Fatalf("calls %d cost %v", e.agent.calls(), x.Assistant.CostUSD)
		}
		if spent, _ := e.s.SpentToday(); spent != 0.07 {
			t.Fatalf("spent %v", spent)
		}
		first, second := e.agent.prompts[0], e.agent.prompts[1]
		if strings.Contains(first, "rejected") || !strings.Contains(second, "Your previous answer was rejected") || !strings.Contains(second, `"ghost-id" is not in the catalogue`) {
			t.Fatalf("retry note missing:\n%s", second)
		}
	})
	t.Run("both fail: a reason in the language of the message", func(t *testing.T) {
		for _, c := range []struct{ msg, want string }{
			{"oprav garáž", "Nepoznal jsem, do kterého projektu to patří. Začni zprávu názvem projektu, třeba \"garage: ...\"."},
			// The message names the project: the question names it back (T-65).
			{"fix the garage", "I could not tell what to do with that. Is it about garage? Say what to do, like \"garage: <task>\"."},
		} {
			e := newEnv(t)
			e.project("garage")
			bad := `{"reply":"x","project_id":"ghost-id","new_project":null,"tasks":[],"start":false}`
			e.answer(bad, 0.01)
			e.answer(bad, 0.01)
			x := e.ask(c.msg, "")
			if x.Assistant.Text != c.want || x.Assistant.Proposal != nil || e.agent.calls() != 2 || x.Assistant.CostUSD != 0.02 {
				t.Fatalf("%q: %q calls %d cost %v", c.msg, x.Assistant.Text, e.agent.calls(), x.Assistant.CostUSD)
			}
		}
	})
	t.Run("not JSON twice", func(t *testing.T) {
		e := newEnv(t)
		e.project("garage")
		e.answer("some prose", 0.01)
		e.answer("more prose", 0.01)
		x := e.ask("oprav garáž", "")
		if !strings.Contains(x.Assistant.Text, "dvakrát nepoužitelná") || !strings.Contains(e.agent.prompts[1], "not a single JSON object") {
			t.Fatalf("%q", x.Assistant.Text)
		}
	})
	t.Run("a new project that exists: the browser says so", func(t *testing.T) {
		e := newEnv(t)
		e.project("garage-door")
		e.answer(newProjectAnswer(), 0.01)
		e.answer(newProjectAnswer(), 0.01)
		x := e.ask("garage door project", "")
		if want := `A project named garage-door already exists. Start the message with "garage-door: " to add the task to it.`; x.Assistant.Text != want {
			t.Fatalf("%q", x.Assistant.Text)
		}
		if !strings.Contains(e.agent.prompts[1], `a project named "garage-door" already exists`) {
			t.Fatalf("retry note:\n%s", e.agent.prompts[1])
		}
		e = newEnv(t)
		e.project("garage-door")
		e.answer(newProjectAnswer(), 0.01)
		e.answer(newProjectAnswer(), 0.01)
		if x := e.ask("založ projekt garáž", ""); !strings.Contains(x.Assistant.Text, "Projekt garage-door už existuje") {
			t.Fatalf("%q", x.Assistant.Text)
		}
	})
	t.Run("a bad name", func(t *testing.T) {
		e := newEnv(t)
		e.project("garage")
		bad := `{"reply":"x","project_id":null,"new_project":{"name":"Yonder Tools","summary":"s"},"tasks":[{"title":"T","size":"m","body":"","after_previous":false}],"start":false}`
		e.answer(bad, 0)
		e.answer(bad, 0)
		if x := e.ask("new project please", ""); !strings.Contains(x.Assistant.Text, "name that is not allowed") {
			t.Fatalf("%q", x.Assistant.Text)
		}
	})
}

// The retry books a second share of the daily cap: with no room left it does not happen.
func TestBadOutputRetryRespectsTheDailyCap(t *testing.T) {
	e := newEnv(t)
	e.project("garage")
	e.s.Cfg.Orchestrator.DailyUSD = e.s.Cfg.Orchestrator.PerMessageUSD // room for exactly one call
	e.answer("prose", 0.01)
	e.answer("prose", 0.01)
	x := e.ask("oprav garáž", "")
	if e.agent.calls() != 1 || x.Assistant.Source != SourceRules || x.Assistant.Text == "" {
		t.Fatalf("calls %d: %+v", e.agent.calls(), x.Assistant)
	}
	// The reservation is back once the message is stored.
	e.s.capMu.Lock()
	inflight := e.s.inflight
	e.s.capMu.Unlock()
	if inflight != 0 {
		t.Fatalf("inflight = %v", inflight)
	}
}

// The log line says what was invalid and nothing of what the owner or the model wrote.
func TestRejectedAnswerIsLoggedWithoutText(t *testing.T) {
	e := newEnv(t)
	e.project("garage")
	var buf bytes.Buffer
	e.s.Log = slog.New(slog.NewTextHandler(&buf, nil))
	const secretMsg = "TOPSECRETMESSAGE oprav garáž"
	for _, bad := range []string{
		`{"reply":"TOPSECRETMODELTEXT","project_id":"TOPSECRETID","new_project":null,"tasks":[],"start":false}`,
		`{"reply":"x","tasks":[],"start":false,"TOPSECRETFIELD":1}`,
		`TOPSECRETPROSE`,
		`{"reply":"x","project_id":null,"new_project":{"name":"TOPSECRET name!","summary":"s"},"tasks":[{"title":"T","size":"m","body":"","after_previous":false}],"start":false}`,
	} {
		e.answer(bad, 0)
		e.answer(bad, 0)
	}
	for i := 0; i < 4; i++ {
		e.ask(secretMsg, "")
	}
	log := buf.String()
	if !strings.Contains(log, "model answer rejected") || !strings.Contains(log, "kind=unknown_project") || !strings.Contains(log, "kind=schema") || !strings.Contains(log, "kind=no_json") || !strings.Contains(log, "kind=bad_name") {
		t.Fatalf("log lacks reasons:\n%s", log)
	}
	if strings.Count(log, "attempt=2") != 4 {
		t.Fatalf("each message logs both attempts:\n%s", log)
	}
	if strings.Contains(strings.ToUpper(log), "TOPSECRET") {
		t.Fatalf("the log carries message or model text:\n%s", log)
	}
}

func TestGardenHouseIsFoundByItsAlias(t *testing.T) {
	e := newEnv(t)
	p := e.houseVault()
	e.project("garage")
	// A prefix names it.
	e.answer(out(p.ID, "Oprava střechy"), 0)
	x := e.askTelegram("Garden House: oprava střechy")
	if pr := x.Assistant.Proposal; pr == nil || pr.ProjectID != p.ID || !pr.Fixed {
		t.Fatalf("prefix: %+v", x.Assistant)
	}
	// The model is told its other names.
	e.answer(out(p.ID, "A"), 0)
	e.askTelegram("najdi Garden House")
	if !strings.Contains(e.agent.last(), "aka: Garden House home; Garden House") {
		t.Fatalf("prompt lacks the aliases:\n%s", e.agent.last())
	}
	// The rules fallback finds it in the text.
	e.agent.err = fmt.Errorf("down")
	x = e.ask("oprav něco ve Garden House zítra", "")
	if pr := x.Assistant.Proposal; pr == nil || pr.ProjectID != p.ID || pr.Source != SourceRules {
		t.Fatalf("name in text: %+v", x.Assistant)
	}
	// /add by alias.
	if res, err := e.s.AddHeld(context.Background(), "garden house", "Opravit střechu", "telegram:1", LangCS); err != nil || len(res.Items) != 1 || res.Items[0].ProjectID != p.ID {
		t.Fatalf("AddHeld: %+v %v", res, err)
	}
}

func TestTelegramGetsFewShortBrainExcerpts(t *testing.T) {
	e := newEnv(t)
	e.project("garage")
	for i := 0; i < 5; i++ {
		writeVaultNote(t, e.vault, fmt.Sprintf("06_Knowledge/Garden%d.md", i), fmt.Sprintf("# Garden House note %d\n\n%s", i, strings.Repeat("roof ", 300)))
	}
	writeVaultNote(t, e.vault, "06_Knowledge/Secret.md", "# Garden House Yonder note\n\nsecret\n")
	e.answer(`{"reply":"Nevím.","project_id":null,"new_project":null,"tasks":[],"start":false}`, 0)
	e.askTelegram("co víme o Garden House")
	prompt := e.agent.last()
	if n := strings.Count(prompt, "[06_Knowledge/Garden"); n != telegramExcerpts {
		t.Fatalf("%d excerpts in the Telegram prompt, want %d:\n%s", n, telegramExcerpts, prompt)
	}
	if strings.Contains(prompt, "Secret.md") || strings.Contains(prompt, "secret\n") {
		t.Fatalf("a Yonder note reached Telegram's prompt")
	}
	for _, l := range strings.Split(prompt, "\n") {
		if strings.HasPrefix(l, "[06_Knowledge/Garden") && len([]rune(l)) > telegramExcerptChars+60 {
			t.Fatalf("excerpt of %d characters", len([]rune(l)))
		}
	}
	if len(prompt) > PromptBudget {
		t.Fatalf("prompt %d > budget", len(prompt))
	}
	// The browser still gets its six, longer.
	e.answer(`{"reply":"Nevím.","project_id":null,"new_project":null,"tasks":[],"start":false}`, 0)
	e.ask("co víme o Garden House", "")
	if n := strings.Count(e.agent.last(), "[06_Knowledge/Garden"); n != 5 {
		t.Fatalf("browser excerpts = %d", n)
	}
}

// "Zkus se podívat do Brainu" has no topic of its own: the notes are picked from the user's earlier
// messages of the chat.
func TestTelegramBrainFollowUpUsesTheChatTopic(t *testing.T) {
	e := newEnv(t)
	e.project("garage")
	writeVaultNote(t, e.vault, "02_Projects/Home/Garden_House.md", "# Garden House\n\n## Status\n\nRoof planning.\n")
	reply := `{"reply":"Nevím.","project_id":null,"new_project":null,"tasks":[],"start":false}`
	e.answer(reply, 0)
	e.askTelegram(msgGarden)
	e.answer(reply, 0)
	e.askTelegram(msgBrain)
	if !strings.Contains(e.agent.last(), "[02_Projects/Home/Garden_House.md]") {
		t.Fatalf("the follow-up got no notes:\n%s", e.agent.last())
	}
	// A browser follow-up is not changed: no topic, no notes.
	e.answer(reply, 0)
	e.ask(msgBrain, "")
	if strings.Contains(e.agent.last(), "Garden_House.md") {
		t.Fatal("the browser prompt changed")
	}
}

func TestPromptStatesWhatEachChannelCanDo(t *testing.T) {
	cat := newCatalogue([]Entry{{ID: "p1", Name: "garage", Where: "VM"}})
	short := BuildPrompt(PromptInput{Message: "hi", Cat: cat, Short: true, Nonce: "n", Today: newEnv(t).now})
	web := BuildPrompt(PromptInput{Message: "hi", Cat: cat, Nonce: "n", Today: newEnv(t).now})
	// Zero Powers: every switch off (powers_test.go covers the switches on).
	for _, want := range []string{"held (#held) until the owner presses Run in the browser", "Creating projects from Telegram is off", "answer or close a decision",
		"remembers only the recent turns of this chat and keeps no standing instructions", "Never promise, offer or agree to anything beyond the above", "I will check later"} {
		if !strings.Contains(short, want) {
			t.Errorf("the Telegram prompt lacks %q", want)
		}
	}
	for _, want := range []string{"propose starting the first filed task", "propose a new project", "answer or close a decision", "keeps no standing instructions", "Never promise, offer or agree to anything beyond the above"} {
		if !strings.Contains(web, want) {
			t.Errorf("the browser prompt lacks %q", want)
		}
	}
	if strings.Contains(web, "held (#held)") || strings.Contains(short, "propose starting the first filed task") {
		t.Error("a channel's capabilities leaked into the other's prompt")
	}
	retry := BuildPrompt(PromptInput{Message: "hi", Cat: cat, Nonce: "n", Today: newEnv(t).now, Retry: "bad things"})
	if !strings.Contains(retry, "Why the previous answer was rejected") || strings.Contains(web, "Why the previous answer was rejected") {
		t.Error("retry note")
	}
}

func TestFallbacksSpeakTheMessagesLanguage(t *testing.T) {
	for _, c := range []struct {
		name string
		ch   Channel
		msg  string
		want string
	}{
		{"browser cs", WebChannel, msgWorkThrough, "Baton teď nepoužívá model (model je nedostupný). Začni zprávu názvem projektu, třeba \"garage: ...\", nebo ho vyber na kartě."},
		{"browser en", WebChannel, "do the things", "Baton is not using the model now (the model could not be reached). Start the message with the project, like \"garage: ...\", or pick one on the card."},
		{"telegram cs", Channel{Name: "telegram", Short: true, Pol: testPol}, msgAddHim, "Model teď není dostupný (model je nedostupný). Zkus to později, nebo úkol přidej přes /add <projekt>: <název>."},
		{"telegram en", Channel{Name: "telegram", Short: true, Pol: testPol}, "add it", "The model is not available now (the model could not be reached). Try again later, or file with /add <project>: <title>."},
	} {
		e := newEnv(t)
		e.project("garage")
		e.agent.err = fmt.Errorf("down")
		x, err := e.s.ProposeIn(context.Background(), c.ch, c.msg, "")
		if err != nil {
			t.Fatal(err)
		}
		if x.Assistant.Text != c.want {
			t.Errorf("%s: %q\nwant %q", c.name, x.Assistant.Text, c.want)
		}
	}
	// A Mac project named in a prefix, a Yonder pseudonym, and an unknown /add name.
	e := newEnv(t)
	e.project("garage")
	e.macProject("dev1", "mac1", "Macproj", "mac item")
	e.pseudonym("dev1", "yonder-7")
	e.agent.err = fmt.Errorf("down")
	if x := e.askTelegram("Macproj: přidej úkol"); strings.Contains(x.Assistant.Text, "není z Telegramu dostupný") || strings.Contains(x.Assistant.Text, "je na Macu") {
		t.Errorf("mac prefix %+v", x.Assistant)
	}
	// The browser keeps its refusal of a pseudonym (Telegram treats it as an unknown name).
	if x := e.ask("yonder-7: přidej úkol", ""); !strings.Contains(x.Assistant.Text, "má vypnuté nahrávání") {
		t.Errorf("pseudonym refusal %q", x.Assistant.Text)
	}
	if _, err := e.s.AddHeld(context.Background(), "nic", "udělat věc", "t", LangCS); err == nil || !strings.Contains(err.Error(), "žádný projekt") {
		t.Errorf("AddHeld cs: %v", err)
	}
	if _, err := e.s.AddHeld(context.Background(), "nothing", "do a thing", "t", LangEN); err == nil || !strings.Contains(err.Error(), "no project") {
		t.Errorf("AddHeld en: %v", err)
	}
}

// yonderEnv is an env with a server project "garage", a Yonder-profile server project "Secretshop"
// and a Yonder-profile Mac project "Macyonder" (uploads on); withYonder false leaves the two out, so
// the names stand for names that do not exist.
func yonderEnv(t *testing.T, withYonder bool) (*env, string) {
	t.Helper()
	e := newEnv(t)
	g := e.project("garage")
	if withYonder {
		n := e.project("Secretshop")
		if _, err := e.db.Exec(`UPDATE projects SET profile = 'yonder' WHERE id = ?`, n.ID); err != nil {
			t.Fatal(err)
		}
		e.satRow("dev1", "project", "n1", map[string]any{"project_id": "n1", "name": "Macyonder", "profile": "yonder", "upload": true})
		e.satRow("dev1", "item", "n1/T-1", map[string]any{"project_id": "n1", "id": "T-1", "title": "x", "status": "Ready"})
		e.pseudonym("dev1", "yonder-7")
	}
	return e, g.ID
}

var nonceRE = regexp.MustCompile(`(DATA |END-)[0-9a-f]{16}`)

// norm makes what Baton said comparable between two envs: the guessed name, the project id and the
// random block markers are replaced.
func norm(s, name, gid string) string {
	s = nonceRE.ReplaceAllString(s, "$1N")
	s = strings.ReplaceAll(s, gid, "GID")
	return regexp.MustCompile("(?i)"+regexp.QuoteMeta(name)).ReplaceAllString(s, "X")
}

// On Telegram a guess at a Yonder project (a name, an id, as new_project, as project_id, as an
// alternative, as a prefix, with /add) is answered byte for byte like a name that does not exist, and
// the Yonder name never reaches the model's prompt.
func TestTelegramYonderGuessIsIndistinguishableFromANonexistentName(t *testing.T) {
	task := `[{"title":"Do it","size":"m","body":"","after_previous":false}]`
	for _, pair := range [][2]string{{"Secretshop", "Ghostshop"}, {"secretshop", "ghostshop"}, {"Macyonder", "Ghostmac"}, {"dev1.n1", "dev1.n2"}, {"yonder-7", "yonder-9"}} {
		yonder, ghost := pair[0], pair[1]
		scenarios := map[string]func(e *env, gid, name string) []string{
			"new_project": func(e *env, gid, name string) []string {
				n, _ := NormalizeName(name)
				e.answer(fmt.Sprintf(`{"reply":"Vytvořím.","project_id":null,"new_project":{"name":%q,"summary":"s"},"tasks":%s,"start":false,"confidence":0.8,"alternatives":[]}`, n, task), 0)
				x := e.askTelegram("přidej projekt X")
				return []string{x.Assistant.Text, x.Assistant.State, fmt.Sprint(x.Assistant.Proposal != nil), fmt.Sprint(e.agent.calls())}
			},
			"project_id": func(e *env, gid, name string) []string {
				bad := fmt.Sprintf(`{"reply":"Hotovo.","project_id":%q,"new_project":null,"tasks":%s,"start":false,"confidence":0.8,"alternatives":[]}`, name, task)
				e.answer(bad, 0.01)
				e.answer(bad, 0.01)
				x := e.askTelegram("přidej úkol do X")
				return []string{x.Assistant.Text, fmt.Sprint(x.Assistant.CostUSD), fmt.Sprint(e.agent.calls()), e.agent.last()}
			},
			"alternatives": func(e *env, gid, name string) []string {
				e.answer(fmt.Sprintf(`{"reply":"Hotovo.","project_id":%q,"new_project":null,"tasks":%s,"start":false,"confidence":0.8,"alternatives":[%q]}`, gid, task, name), 0)
				x := e.askTelegram("přidej úkol")
				return []string{x.Assistant.Text, fmt.Sprint(x.Assistant.Proposal.Alternatives), x.Assistant.State}
			},
			"prefix": func(e *env, gid, name string) []string {
				e.answer(out(gid, "Do it"), 0)
				x := e.askTelegram(name + ": přidej úkol")
				return []string{x.Assistant.Text, fmt.Sprint(x.Assistant.Proposal.Fixed), x.Assistant.State, e.agent.last()}
			},
			"/add": func(e *env, gid, name string) []string {
				_, err := e.s.AddHeld(context.Background(), name, "Do it", "t", LangCS)
				return []string{fmt.Sprint(err), fmt.Sprint(errors.Is(err, ErrNotFromHere))}
			},
		}
		for sc, run := range scenarios {
			en, eg := yonderEnv(t, true)
			ge, gg := yonderEnv(t, false)
			a, b := run(en, eg, yonder), run(ge, gg, ghost)
			for i := range a {
				if x, y := norm(a[i], yonder, eg), norm(b[i], ghost, gg); x != y {
					t.Errorf("%s %q vs %q, part %d differs:\n%q\n%q", sc, yonder, ghost, i, x, y)
				}
			}
			if strings.Contains(strings.Join(a, "\n"), "Secretshop") && !strings.EqualFold(yonder, "Secretshop") {
				t.Errorf("%s: a reply names Secretshop", sc)
			}
			// What the model was shown never names the Yonder projects.
			if en.agent.calls() > 0 {
				for _, p := range en.agent.prompts {
					// the owner's own text may repeat what he typed; nothing else may name them.
					p = regexp.MustCompile("(?i)"+regexp.QuoteMeta(yonder)).ReplaceAllString(p, "X")
					if strings.Contains(p, "Secretshop") || strings.Contains(p, "Macyonder") {
						t.Errorf("%s: the prompt names a Yonder project", sc)
					}
				}
			}
		}
	}
	// The browser keeps what it does: it may name them.
	e, _ := yonderEnv(t, true)
	e.answer(`{"reply":"x","project_id":null,"new_project":{"name":"secretshop","summary":"s"},"tasks":[{"title":"T","size":"m","body":"","after_previous":false}],"start":false}`, 0)
	e.answer(`{"reply":"x","project_id":null,"new_project":{"name":"secretshop","summary":"s"},"tasks":[{"title":"T","size":"m","body":"","after_previous":false}],"start":false}`, 0)
	if x := e.ask("new project", ""); !strings.Contains(x.Assistant.Text, "Secretshop") {
		t.Errorf("the browser's reply %q", x.Assistant.Text)
	}
}

// An alternative the channel does not offer is dropped, the rest of the answer stands.
func TestUnofferedAlternativesAreDropped(t *testing.T) {
	e := newEnv(t)
	g := e.project("garage")
	sp := e.project("secretshop")
	if _, err := e.db.Exec(`UPDATE projects SET profile = 'yonder' WHERE id = ?`, sp.ID); err != nil {
		t.Fatal(err)
	}
	e.answer(fmt.Sprintf(`{"reply":"Zapíšu.","project_id":%q,"new_project":null,"tasks":[{"title":"Do it","size":"m","body":"","after_previous":false}],"start":false,"confidence":0.8,"alternatives":["secretshop","ghost"]}`, g.ID), 0.01)
	x := e.askTelegram("přidej úkol do garage")
	pr := x.Assistant.Proposal
	if pr == nil || pr.ProjectID != g.ID || len(pr.Alternatives) != 0 || e.agent.calls() != 1 || x.Assistant.State != StateProposed {
		t.Fatalf("assistant %+v calls %d", x.Assistant, e.agent.calls())
	}
}

// A note that starts with "## Status" is no project's name; neither is any generic heading.
func TestGenericHeadingsAreNoAliases(t *testing.T) {
	e := newEnv(t)
	p := e.project("garage")
	writeVaultNote(t, e.vault, "02_Projects/Garage/Garage.md", "## Status\n\nDoor relay works.\n")
	if err := projects.SetBrainNote(e.db, p.ID, "02_Projects/Garage/Garage.md"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.Path, "README.md"), []byte("# Notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cat, _ := e.s.Catalogue()
	if got, _ := cat.Get(p.ID); len(got.Aliases) != 0 {
		t.Fatalf("aliases = %v", got.Aliases)
	}
	if _, err := e.s.AddHeld(context.Background(), "status", "x", "t", LangEN); !errors.Is(err, ErrInvalid) {
		t.Fatalf("/add status = %v", err)
	}
	if e := nameInText("what is the status of things", cat); e != nil {
		t.Fatalf("nameInText found %v", e.Name)
	}
	// A new project called "status" is not refused as existing through that alias.
	proj := `{"reply":"x","project_id":null,"new_project":{"name":"status","summary":"s"},"tasks":[{"title":"T","size":"m","body":"","after_previous":false}],"start":false}`
	e.answer(proj, 0)
	if x := e.ask("new project status", ""); x.Assistant.Proposal == nil || x.Assistant.Proposal.NewProject == nil || e.agent.calls() != 1 {
		t.Fatalf("a new project called status: %+v calls %d", x.Assistant, e.agent.calls())
	}
	// The stoplist, and only the note's own title (front matter or "# ") counts.
	for _, g := range []string{"Status", "README", "TODO", "API", "Docs", "Overview", "History", "Decisions", "Plan", "Backlog", "Index", "Notes"} {
		if got := cleanAliases(testPol, []string{g}, "x-y", "id"); len(got) != 0 {
			t.Errorf("%q became an alias: %v", g, got)
		}
	}
	m, ok := readNote(testPol, filepath.Join(e.vault, "02_Projects/Garage/Garage.md"), "02_Projects/Garage/Garage.md")
	if !ok || m.AliasTitle != "" || m.Title != "Status" {
		t.Fatalf("note meta %+v", m)
	}
	writeVaultNote(t, e.vault, "02_Projects/Garage/G2.md", "---\ntitle: Garage door\n---\n## Status\n\nx\n")
	if m, _ := readNote(testPol, filepath.Join(e.vault, "02_Projects/Garage/G2.md"), "02_Projects/Garage/G2.md"); m.AliasTitle != "Garage door" {
		t.Fatalf("front matter title: %+v", m)
	}
	writeVaultNote(t, e.vault, "02_Projects/Garage/G3.md", "Intro.\n\n# Garage opener\n\n## Status\n")
	if m, _ := readNote(testPol, filepath.Join(e.vault, "02_Projects/Garage/G3.md"), "02_Projects/Garage/G3.md"); m.AliasTitle != "Garage opener" {
		t.Fatalf("h1: %+v", m)
	}
}

// With no room in the daily cap the retry does not happen and the reply says that.
func TestCappedRetryHasItsOwnReply(t *testing.T) {
	for _, c := range []struct{ msg, want string }{
		{"oprav garáž", "Odpověď modelu byla nepoužitelná a denní limit nenechává místo na druhý pokus. Zkus to později, nebo na začátek napiš projekt: \"projekt: úkol\"."},
		{"fix the garage", "The model's answer was not usable, and today's cap leaves no room for a second try. Try again later, or name the project first, like \"project: task\"."},
	} {
		e := newEnv(t)
		e.project("garage")
		e.s.Cfg.Orchestrator.DailyUSD = e.s.Cfg.Orchestrator.PerMessageUSD
		e.answer("prose", 0.01)
		e.answer("prose", 0.01)
		x := e.ask(c.msg, "")
		if x.Assistant.Text != c.want || e.agent.calls() != 1 {
			t.Errorf("%q calls %d", x.Assistant.Text, e.agent.calls())
		}
	}
}

// Telegram's prompt never quotes notes about people.
func TestTelegramSkipsNotesAboutPeople(t *testing.T) {
	e := newEnv(t)
	e.project("garage")
	writeVaultNote(t, e.vault, "01_Context/People/Jana Novakova.md", "# Jana Novakova garage\n\nPrivate: phone number.\n")
	writeVaultNote(t, e.vault, "06_Knowledge/Garage.md", "# Garage door notes\n\nRelay on GPIO 4.\n")
	reply := `{"reply":"Nevím.","project_id":null,"new_project":null,"tasks":[],"start":false}`
	e.answer(reply, 0)
	e.askTelegram("co víme o garage")
	if p := e.agent.last(); strings.Contains(p, "01_Context/People") || strings.Contains(p, "phone number") || !strings.Contains(p, "[06_Knowledge/Garage.md]") {
		t.Fatalf("telegram prompt:\n%s", p)
	}
	// The browser keeps them.
	e.answer(reply, 0)
	e.ask("co víme o garage", "")
	if !strings.Contains(e.agent.last(), "01_Context/People/Jana Novakova.md") {
		t.Fatal("the browser lost the notes about people")
	}
}

func TestDetectNeedsARealSignal(t *testing.T) {
	for _, c := range []struct {
		in   string
		l    Lang
		sign bool
	}{
		{"KDE plasma is the best", LangEN, true},
		{"Garden House", LangEN, false},
		{"ok", LangEN, false},
		{"", LangEN, false},
		{"El café está listo, ano", LangEN, false},   // acute vowels and one weak word are no Czech
		{"Dej to do projektu garage", LangEN, false}, // "to" and "do" are Czech words too
		{"a co dal", LangEN, false},
		{"no na on", LangEN, false},
		{"jak mam", LangCS, true},  // two weak words
		{"jak jde", LangEN, false}, // one weak word
		{"how is the yak", LangEN, true},
		{"Přidej to", LangCS, true},
		{"zkus to", LangCS, true},
		{"mam ano", LangCS, true},
	} {
		l, ok := Detect(c.in)
		if l != c.l || ok != c.sign {
			t.Errorf("Detect(%q) = %s %v, want %s %v", c.in, l, ok, c.l, c.sign)
		}
	}
}

// A message with no signal of its own (a name) is answered in the chat's language, and the exchange
// says which.
func TestLanguageFallsBackToTheChat(t *testing.T) {
	e := newEnv(t)
	e.project("garage")
	reply := `{"reply":"Nevím.","project_id":null,"new_project":null,"tasks":[],"start":false}`
	e.answer(reply, 0)
	if x := e.askTelegram(msgGarden); x.Lang != LangEN {
		t.Fatalf("first message: %s", x.Lang)
	}
	e.answer(reply, 0)
	e.askTelegram("přidej úkol do garage")
	e.answer(reply, 0)
	if x := e.askTelegram(msgGarden); x.Lang != LangCS {
		t.Fatalf("name after a Czech message: %s", x.Lang)
	}
}

// A "# comment" in a code block is no title: the note's alias comes from outside the fences.
func TestNoteTitleIgnoresCodeBlocks(t *testing.T) {
	e := newEnv(t)
	for name, c := range map[string]struct{ body, want string }{
		"only fenced":  {"```bash\n# fenced comment\n```\n\n## Status\n\nok\n", ""},
		"tilde fence":  {"~~~\n# fenced comment\n~~~\n", ""},
		"real after":   {"```\n# fenced\n```\n\n# Garage opener\n", "Garage opener"},
		"front matter": {"---\ntitle: Garage door\n---\n```\n# fenced\n```\n", "Garage door"},
		"plain first":  {"# Garage opener\n\n```\n# fenced\n```\n", "Garage opener"},
	} {
		rel := "02_Projects/G/" + strings.ReplaceAll(name, " ", "_") + ".md"
		writeVaultNote(t, e.vault, rel, c.body)
		m, ok := readNote(testPol, filepath.Join(e.vault, rel), rel)
		if !ok || m.AliasTitle != c.want {
			t.Errorf("%s: AliasTitle = %q (%v), want %q", name, m.AliasTitle, ok, c.want)
		}
	}
}

// The bot decides the language once and hands it to ProposeIn: the card and the orchestrator's
// replies (fallbacks, bad-output reasons) never differ.
func TestChannelLangOverridesTheThreadsGuess(t *testing.T) {
	e := newEnv(t)
	e.project("garage")
	ch := e.telegram()
	ch.Lang = LangCS
	e.agent.err = fmt.Errorf("down")
	x, err := e.s.ProposeIn(context.Background(), ch, "Garden House", "") // no signal, an empty thread: English without the override
	if err != nil {
		t.Fatal(err)
	}
	if x.Lang != LangCS || !strings.Contains(x.Assistant.Text, "Model teď není dostupný") {
		t.Fatalf("lang %s, reply %q", x.Lang, x.Assistant.Text)
	}
	e.agent.err = nil
	bad := `{"reply":"x","project_id":"ghost-id","new_project":null,"tasks":[],"start":false}`
	e.answer(bad, 0)
	e.answer(bad, 0)
	if x, _ := e.s.ProposeIn(context.Background(), ch, "Garden House", ""); !strings.Contains(x.Assistant.Text, "Nepoznal jsem") {
		t.Fatalf("bad-output reply %q", x.Assistant.Text)
	}
	// Without it the message's own signal and then the thread decide.
	e.agent.err = fmt.Errorf("down")
	if x, _ := e.s.ProposeIn(context.Background(), e.telegram(), "add the thing", ""); x.Lang != LangEN {
		t.Fatalf("lang %s", x.Lang)
	}
}

// If a Yonder project ever reaches the refusal it answers exactly like an unknown name and never
// names the project; any other answer is generic and never names one either.
func TestTelegramRefusalDefensiveYonderBranch(t *testing.T) {
	yonder := Entry{ID: "x", Name: "Secretshop", Profile: "yonder", Mac: true}
	for _, l := range []Lang{LangEN, LangCS} {
		unknown := noProjectText(l, "guess")
		if got := telegramRefusal(testPol, yonder, l, unknown); got != unknown || strings.Contains(got, "Secretshop") {
			t.Errorf("%s: %q", l, got)
		}
		if got := (Channel{Short: true, Pol: testPol}).notHere(yonder, l, "u"); got != "u" {
			t.Errorf("notHere %q", got)
		}
		if got := telegramRefusal(testPol, Entry{Name: "Macproj", Mac: true, Profile: "private"}, l, unknown); strings.Contains(got, "Macproj") || got == unknown {
			t.Errorf("mac: %q", got)
		}
	}
}
