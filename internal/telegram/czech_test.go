package telegram

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/backlog"
)

// Baton's own words follow the language of the owner's message: Czech when they write Czech, English
// otherwise. The model's reply is in his language already.
func TestCzechMessageGetsACzechCardAndConfirmation(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	e.agent.answer(proposal(p.ID, "Opravit střechu"), 0.002)
	e.handle(msg(1, "alpha: přidej opravu střechy"))
	sends := e.api.of("sendMessage")
	text := fmt.Sprint(sends[0].Body["text"])
	for _, want := range []string{"Projekt: alpha", "Opravit střechu", "Zapsané úkoly čekají na Run v prohlížeči."} {
		if !strings.Contains(text, want) {
			t.Errorf("card %q lacks %q", text, want)
		}
	}
	rows := buttons(t, sends[0])
	if len(rows) != 1 || len(rows[0]) != 3 || rows[0][0].Text != "Zapsat" || rows[0][1].Text != "Změnit projekt" || rows[0][2].Text != "Zahodit" {
		t.Fatalf("buttons = %+v", rows)
	}
	// The pick list and its Back button.
	e.handle(press(2, rows[0][1].Data))
	edits := e.api.of("editMessageReplyMarkup")
	pick := buttons(t, call{Body: map[string]any{"reply_markup": edits[0].Body["reply_markup"]}})
	if last := pick[len(pick)-1][0]; last.Text != "Zpět" {
		t.Fatalf("back button %q", last.Text)
	}
	e.handle(press(3, rows[0][0].Data)) // File
	if got := e.items(p); len(got) != 1 || !contains(got[0].Tags, backlog.TagHeld) {
		t.Fatalf("items %+v", got)
	}
	toasts := e.api.of("answerCallbackQuery")
	if got := fmt.Sprint(toasts[len(toasts)-1].Body["text"]); got != "Zapsáno." {
		t.Errorf("toast %q", got)
	}
	filed := e.api.sent()[len(e.api.sent())-1]
	if !strings.Contains(filed, "Zapsáno T-1 v projektu alpha, úkol čeká.") || !strings.Contains(filed, "Run v prohlížeči") || !strings.Contains(filed, "/#/board") {
		t.Errorf("filed text %q", filed)
	}
	// A second press: the card is dealt with.
	e.handle(press(4, rows[0][0].Data))
	toasts = e.api.of("answerCallbackQuery")
	if got := fmt.Sprint(toasts[len(toasts)-1].Body["text"]); got != "Tento návrh už byl vyřízen." {
		t.Errorf("second press toast %q", got)
	}
}

func TestEnglishMessageStillGetsEnglish(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	e.agent.answer(proposal(p.ID, "Fix the roof"), 0)
	e.handle(msg(1, "alpha: fix the roof"))
	text := e.api.sent()[0]
	if !strings.Contains(text, "Project: alpha") || strings.Contains(text, "Projekt") {
		t.Fatalf("card %q", text)
	}
}

func TestCzechCommands(t *testing.T) {
	e := newEnv(t)
	e.project("alpha", "Prvni ukol")
	e.handle(msg(1, "/add alpha: opravit střechu"))
	e.handle(msg(2, "/add nic: udělat věc"))
	e.handle(msg(3, "/add špatně"))
	e.handle(msg(4, "/status"))
	e.handle(msg(5, "/help"))
	e.handle(msg(6, "/new"))
	sent := e.api.sent()
	if len(sent) != 6 {
		t.Fatalf("sent = %q", sent)
	}
	for i, want := range []string{"Zapsáno T-2 v projektu alpha, úkol čeká.", "žádný projekt", "Použij: /add <projekt>: <název>", "Otevřené: alpha 2", "Napiš, co chceš", "Nová konverzace začala."} {
		if !strings.Contains(sent[i], want) {
			t.Errorf("answer %d = %q, want %q", i+1, sent[i], want)
		}
	}
	// An English message switches back; so does a restart that finds an English thread.
	e.agent.answer(`{"reply":"Ok.","project_id":null,"new_project":null,"tasks":[],"start":false}`, 0)
	e.handle(msg(7, "what is open"))
	e.handle(msg(8, "/status"))
	if s := e.api.sent(); !strings.Contains(s[len(s)-1], "Open: alpha") {
		t.Errorf("status after an English message = %q", s[len(s)-1])
	}
	e.bot.lastLang = ""
	e.handle(msg(9, "/status"))
	if s := e.api.sent(); !strings.Contains(s[len(s)-1], "Open: alpha") {
		t.Errorf("status with the thread's language = %q", s[len(s)-1])
	}
}

func TestCzechErrorsAndLimits(t *testing.T) {
	e := newEnv(t)
	e.handle(msg(1, strings.Repeat("přidej ", 700)))
	if s := e.api.sent(); len(s) != 1 || s[0] != "Zpráva má mít 1 až 4000 znaků." {
		t.Fatalf("sent = %q", s)
	}
}

// A conversation in which the model reaches for the Mac project "baton". Telegram offers it now
// (T-43): the card is in Czech and files through the satellite; naming it as a new project says it
// exists, in Czech, instead of "could not understand".
func TestMacProjectFixtureAnsweredInCzech(t *testing.T) {
	file := `{"reply":"Hotovo.","project_id":"d-0123abcd.mac1","new_project":null,"tasks":[{"title":"X","size":"m","body":"","after_previous":false}],"start":false,"confidence":0.8,"alternatives":[]}`
	create := `{"reply":"Vytvořím.","project_id":null,"new_project":{"name":"baton","summary":"Baton"},"tasks":[{"title":"X","size":"m","body":"","after_previous":false}],"start":false,"confidence":0.8,"alternatives":[]}`
	e := newEnv(t)
	e.project("alpha")
	e.satMac("d-0123abcd", "mac1", "baton", "private", true, "T-1", "mac item")
	e.agent.answer(file, 0.01)
	e.handle(msg(1, "přidej ho"))
	sends := e.api.of("sendMessage")
	if len(sends) != 1 {
		t.Fatalf("sends = %d", len(sends))
	}
	text := fmt.Sprint(sends[0].Body["text"])
	if !strings.Contains(text, "Projekt: baton") || !strings.Contains(text, "Zapsané úkoly čekají na Run") || sends[0].Body["reply_markup"] == nil {
		t.Errorf("card %q", text)
	}
	e = newEnv(t)
	e.project("alpha")
	e.satMac("d-0123abcd", "mac1", "baton", "private", true, "T-1", "mac item")
	e.agent.answer(create, 0.01)
	e.agent.answer(create, 0.01)
	e.handle(msg(1, "přidej projekt Baton"))
	sends = e.api.of("sendMessage")
	if len(sends) != 1 || !strings.Contains(fmt.Sprint(sends[0].Body["text"]), "už existuje") {
		t.Errorf("sends %v", sends)
	}
}

// "Garden House" is cabin-notes: its README says so.
func TestGardenHouseByAliasOverTelegram(t *testing.T) {
	e := newEnv(t)
	p := e.project("cabin-notes")
	if err := os.WriteFile(filepath.Join(p.Path, "README.md"), []byte("# Garden House\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.handle(msg(1, "/add Garden House: opravit střechu"))
	if s := e.api.sent(); len(s) != 1 || !strings.Contains(s[0], "Zapsáno T-1 v projektu cabin-notes") {
		t.Fatalf("sent = %q", s)
	}
	if got := e.items(p); len(got) != 1 {
		t.Fatalf("items %d", len(got))
	}
}

// A message with no signal of its own (a project name) is answered in the language of the chat so
// far, card and buttons included; /add's reply never mixes languages.
func TestNameOnlyMessageKeepsTheChatsLanguage(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	e.agent.answer(proposal(p.ID, "Opravit střechu"), 0)
	e.handle(msg(1, "přidej opravu střechy"))
	e.agent.answer(proposal(p.ID, "Střecha"), 0)
	e.handle(msg(2, "Garden House"))
	sends := e.api.of("sendMessage")
	text := fmt.Sprint(sends[1].Body["text"])
	if !strings.Contains(text, "Projekt: alpha") || buttons(t, sends[1])[0][0].Text != "Zapsat" {
		t.Fatalf("card for a bare name: %q", text)
	}
	// The button's language is the chat's too (the name alone has no signal).
	e.handle(press(3, buttons(t, sends[1])[0][0].Data))
	if last := e.api.sent()[len(e.api.sent())-1]; !strings.Contains(last, "Zapsáno T-1 v projektu alpha") {
		t.Fatalf("filed text %q", last)
	}
	// /add: a name-only argument follows the chat, and the whole reply is in one language.
	e.handle(msg(4, "/add alpha: Střecha"))
	e.handle(msg(5, "/add alpha: Roof"))
	sent := e.api.sent()
	if !strings.Contains(sent[len(sent)-2], "Zapsáno") || strings.Contains(sent[len(sent)-2], "Filed") {
		t.Fatalf("cs /add: %q", sent[len(sent)-2])
	}
	if !strings.Contains(sent[len(sent)-1], "Zapsáno") { // "Roof" has no signal: the chat's language
		t.Fatalf("name-only /add: %q", sent[len(sent)-1])
	}
	e.handle(msg(6, "/add nosuch: fix the roof"))
	if s := e.api.sent(); !strings.Contains(s[len(s)-1], "no project") || strings.Contains(s[len(s)-1], "žádný") {
		t.Fatalf("en /add: %q", s[len(s)-1])
	}
}

// The bot's language reaches ProposeIn: after a Czech /add (which is not in the thread) a name-only
// message gets a Czech reason from the orchestrator, like the rest of the bot's words.
func TestBotLanguageReachesTheOrchestratorsReplies(t *testing.T) {
	e := newEnv(t)
	e.project("alpha")
	e.handle(msg(1, "/add alpha: přidej střechu"))
	bad := `{"reply":"x","project_id":"ghost-id","new_project":null,"tasks":[],"start":false}`
	e.agent.answer(bad, 0)
	e.agent.answer(bad, 0)
	e.handle(msg(2, "Garden House"))
	if s := e.api.sent(); !strings.Contains(s[len(s)-1], "Nepoznal jsem, do kterého projektu to patří") {
		t.Fatalf("reply %q", s[len(s)-1])
	}
}
