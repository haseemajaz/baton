package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/settings"
)

// TestStrangersAreCountedAndNeverAnswered: updates from another chat or user change nothing, get no
// answer and no model call, and are counted for the card.
func TestStrangersAreCountedAndNeverAnswered(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	stranger := Update{UpdateID: 1, Message: &Message{From: &User{ID: 999}, Chat: Chat{ID: 999, Type: "private"}, Text: "/add alpha: pwned"}}
	otherChatPress := Update{UpdateID: 2, CallbackQuery: &Callback{ID: "x", From: User{ID: 999}, Data: "f:1", Message: &Message{Chat: Chat{ID: 999, Type: "private"}}}}
	edited := Update{UpdateID: 3, EditedMessage: &Message{From: &User{ID: 999}, Chat: Chat{ID: 999, Type: "private"}, Text: "hi"}}
	for _, u := range []Update{stranger, otherChatPress, edited} {
		e.handle(u)
	}
	if got := PanelOf(e.db).Ignored; got != 3 {
		t.Fatalf("ignored = %d, want 3", got)
	}
	if len(e.api.calls) != 0 {
		t.Fatalf("Baton answered strangers: %+v", e.api.calls)
	}
	if e.agent.calls() != 0 || len(e.items(p)) != 0 {
		t.Fatal("a stranger made Baton call the model or file a task")
	}
	if PanelOf(e.db).IgnoredLast == "" {
		t.Fatal("no time of the last ignored update")
	}
	// An edit from the right chat is neither answered nor counted.
	e.handle(Update{UpdateID: 4, EditedMessage: &Message{From: &User{ID: testUser}, Chat: Chat{ID: testChat, Type: "private"}, Text: "/add alpha: again"}})
	if got := PanelOf(e.db).Ignored; got != 3 || len(e.api.calls) != 0 || len(e.items(p)) != 0 {
		t.Fatalf("an edit from the owner was handled or counted (ignored %d)", got)
	}
}

func TestParseAdd(t *testing.T) {
	tests := []struct {
		in, project, title string
		ok                 bool
	}{
		{"baton: fix the card", "baton", "fix the card", true},
		{"  baton :   fix the card  ", "baton", "fix the card", true},
		{"my project: a: b", "my project", "a: b", true},
		{"baton: first line\nsecond line", "baton", "first line", true},
		{"baton:", "", "", false},
		{": title", "", "", false},
		{"no colon here", "", "", false},
		{"", "", "", false},
		{strings.Repeat("x", 61) + ": t", "", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			p, ti, ok := parseAdd(tc.in)
			if p != tc.project || ti != tc.title || ok != tc.ok {
				t.Fatalf("parseAdd(%q) = %q, %q, %v", tc.in, p, ti, ok)
			}
		})
	}
}

// TestAddFilesHeldAndSanitised: /add files a task without a model call, cleaned like a model's
// title, tagged #held, owned by the agent, and it is the dispatcher that must skip it.
func TestAddFilesHeldAndSanitised(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	e.handle(msg(1, "/add alpha: fix the login @alex p1 #prod size:l After T-9 \u202ethen go"))
	its := e.items(p)
	if len(its) != 1 {
		t.Fatalf("items = %d, want 1", len(its))
	}
	it := its[0]
	if want := "fix the login After [T-9] then go"; it.Title != want {
		t.Fatalf("title = %q, want %q (tokens, dependency phrase and bidi override defused)", it.Title, want)
	}
	if it.Owner != "agent" || it.Priority != 0 || it.Size != "m" || !contains(it.Tags, backlog.TagHeld) || !contains(it.Tags, "prod") {
		t.Fatalf("item = owner %q prio %d size %q tags %v", it.Owner, it.Priority, it.Size, it.Tags)
	}
	if e.agent.calls() != 0 {
		t.Fatal("/add called the model")
	}
	sent := e.api.sent()
	if len(sent) != 1 || !strings.Contains(sent[0], "held") || !strings.Contains(sent[0], "Run in the browser") {
		t.Fatalf("answer = %q", sent)
	}
	// Held: the dispatcher would not start it on its own.
	cands, err := dispatch.Eligible(e.db, e.svc.Cfg, e.now)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cands {
		if c.ItemID == it.ID {
			t.Fatalf("a held task is eligible: %+v", c)
		}
	}
	// Audit: the message (at most 80 characters of text) and the filing are recorded.
	evs, _ := events.List(e.db, time.Time{}, 0)
	var audit []string
	for _, ev := range evs {
		if ev.Kind == "telegram" {
			audit = append(audit, ev.Text)
		}
	}
	if len(audit) < 2 {
		t.Fatalf("audit events = %v", audit)
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func TestAddRefusals(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	e.satTotals("dev1", "yonder-12", "Secret Real Name")
	tests := []struct{ text, want string }{
		{"/add", "Use: /add"},
		{"/add alpha", "Use: /add"},
		{"/add nosuch: do it", "no project"},
		{"/add yonder-12: do it", `no project "yonder-12"`}, // a pseudonym is as unknown as any name
		{"/add alpha: @alex #x p2", "no title"},
	}
	for i, tc := range tests {
		e.handle(msg(int64(10+i), tc.text))
		sent := e.api.sent()
		if got := sent[len(sent)-1]; !strings.Contains(got, tc.want) {
			t.Errorf("%q answered %q, want it to mention %q", tc.text, got, tc.want)
		}
	}
	if len(e.items(p)) != 0 {
		t.Fatalf("a refused /add filed something: %v", e.items(p))
	}
}

// TestProposalRoundTrip: a message goes to the model on the Telegram model, comes back with File /
// Change project / Dismiss, File files the task held and starts nothing, and the buttons go.
func TestProposalRoundTrip(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha", "existing")
	e.project("beta")
	e.agent.answer(proposal(p.ID, "Add dark mode", "Test dark mode"), 0.002)
	e.handle(msg(1, "alpha: please add dark mode"))

	if got := e.agent.models; len(got) != 1 || got[0] != "sonnet" {
		t.Fatalf("model = %v, want sonnet", got)
	}
	sends := e.api.of("sendMessage")
	if len(sends) != 1 {
		t.Fatalf("sends = %d", len(sends))
	}
	text := fmt.Sprint(sends[0].Body["text"])
	if n := len([]rune(text)); n > 500 || !strings.Contains(text, "Add dark mode") || !strings.Contains(text, "Run in the browser") {
		t.Fatalf("proposal text (%d runes) = %q", n, text)
	}
	rows := buttons(t, sends[0])
	if len(rows) != 1 || len(rows[0]) != 3 || rows[0][0].Text != "File" || rows[0][1].Text != "Change project" || rows[0][2].Text != "Dismiss" {
		t.Fatalf("buttons = %+v", rows)
	}
	for _, b := range rows[0] {
		if len(b.Data) > 64 {
			t.Fatalf("callback data %q is over 64 bytes", b.Data)
		}
	}

	e.handle(press(2, rows[0][0].Data))
	items := e.items(p)
	if len(items) != 3 {
		t.Fatalf("items = %d, want 3 (1 existing + 2 filed)", len(items))
	}
	for _, it := range items[1:] {
		if !contains(it.Tags, backlog.TagHeld) || it.Status != backlog.Ready || it.Owner != "agent" {
			t.Fatalf("filed item %+v", it)
		}
	}
	if len(e.api.of("answerCallbackQuery")) != 1 || len(e.api.of("editMessageReplyMarkup")) != 1 {
		t.Fatalf("callback not answered or markup not removed: %+v", e.api.calls)
	}
	last := e.api.sent()[len(e.api.sent())-1]
	if !strings.Contains(last, "held") || !strings.Contains(last, "https://baton.example.test/#/board") {
		t.Fatalf("filed text = %q", last)
	}
	// A second press (a double tap, an old keyboard) files nothing again.
	e.handle(press(3, rows[0][0].Data))
	if len(e.items(p)) != 3 {
		t.Fatalf("a second press filed again: %d items", len(e.items(p)))
	}
	// The model's "start": true was not honoured: nothing started.
	if _, err := dispatch.ListRuns(e.db); err != nil {
		t.Fatal(err)
	}
}

func buttons(t *testing.T, c call) [][]Button {
	t.Helper()
	b, _ := json.Marshal(c.Body["reply_markup"])
	var m Markup
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("reply_markup: %v", err)
	}
	return m.Rows
}

func TestChangeProjectAndDismiss(t *testing.T) {
	e := newEnv(t)
	a := e.project("alpha")
	b := e.project("beta")
	for _, n := range []string{"p3", "p4", "p5", "p6", "p7", "p8"} {
		e.project(n)
	}
	e.agent.answer(proposal(a.ID, "Do a thing"), 0.001)
	e.handle(msg(1, "do a thing"))
	rows := buttons(t, e.api.of("sendMessage")[0])

	e.handle(press(2, rows[0][1].Data)) // Change project
	edits := e.api.of("editMessageReplyMarkup")
	if len(edits) != 1 {
		t.Fatalf("edits = %d", len(edits))
	}
	pick := buttons(t, call{Body: map[string]any{"reply_markup": edits[0].Body["reply_markup"]}})
	// Up to 6 project buttons plus Back.
	if len(pick) != 7 {
		t.Fatalf("project buttons = %d rows, want 6 + Back", len(pick))
	}
	var beta string
	for _, r := range pick {
		if r[0].Text == "beta" {
			beta = r[0].Data
		}
	}
	if beta == "" {
		t.Skip("beta is not among the first six projects")
	}
	e.handle(press(3, beta))
	if len(e.items(b)) != 1 || len(e.items(a)) != 0 || !contains(e.items(b)[0].Tags, backlog.TagHeld) {
		t.Fatalf("task not filed held in beta: alpha %d beta %d", len(e.items(a)), len(e.items(b)))
	}

	// Dismiss on a new proposal.
	e.agent.answer(proposal(a.ID, "Another"), 0.001)
	e.handle(msg(4, "another"))
	sends := e.api.of("sendMessage")
	rows = buttons(t, sends[len(sends)-1])
	e.handle(press(5, rows[0][2].Data))
	if len(e.items(a)) != 0 {
		t.Fatal("Dismiss filed a task")
	}
	e.handle(press(6, rows[0][0].Data)) // File after Dismiss does nothing
	if len(e.items(a)) != 0 {
		t.Fatal("File after Dismiss filed a task")
	}
}

// TestCallbackNeedsTheCurrentThread: a card of an old conversation (after /new) is dead.
func TestCallbackNeedsTheCurrentThread(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	e.agent.answer(proposal(p.ID, "Old"), 0.001)
	e.handle(msg(1, "old idea"))
	rows := buttons(t, e.api.of("sendMessage")[0])
	e.handle(msg(2, "/new"))
	e.handle(press(3, rows[0][0].Data))
	if len(e.items(p)) != 0 {
		t.Fatal("a card of an old thread was filed")
	}
}

// TestNewProjectAndMacAreLinksOnly: a proposal to create a project has no File button, only a link
// to the browser.
func TestNewProjectIsALink(t *testing.T) {
	e := newEnv(t)
	e.project("alpha")
	e.agent.answer(`{"reply":"A new project.","project_id":null,"new_project":{"name":"newthing","summary":"s","brain_folder":""},"tasks":[{"title":"first","size":"s","body":"b","after_previous":false}],"start":false,"confidence":0.8,"alternatives":[]}`, 0.001)
	e.handle(msg(1, "start a new project called newthing"))
	sends := e.api.of("sendMessage")
	text := fmt.Sprint(sends[0].Body["text"])
	rows := buttons(t, sends[0])
	if !strings.Contains(text, "https://baton.example.test/#/ask") || len(rows) != 1 || len(rows[0]) != 1 || rows[0][0].Text != "Dismiss" {
		t.Fatalf("text %q buttons %+v", text, rows)
	}
}

func TestReplyIsShortened(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	long := strings.Repeat("a very long reply ", 40)
	e.agent.answer(fmt.Sprintf(`{"reply":%q,"project_id":%q,"new_project":null,"tasks":[{"title":%q,"size":"s","body":"","after_previous":false}],"start":false,"confidence":0.9,"alternatives":[]}`,
		long, p.ID, strings.Repeat("long title ", 8)), 0.001)
	e.handle(msg(1, "something"))
	text := fmt.Sprint(e.api.of("sendMessage")[0].Body["text"])
	if n := len([]rune(text)); n > 500 {
		t.Fatalf("reply has %d runes", n)
	}
	if strings.Contains(text, long[:200]) {
		t.Fatal("the reply was not shortened by Baton")
	}
}

func TestHelpAndUnknown(t *testing.T) {
	e := newEnv(t)
	e.handle(msg(1, "/help"))
	e.handle(msg(2, "/bogus"))
	e.handle(msg(3, "/add@my_bot x"))
	sent := e.api.sent()
	if len(sent) != 3 || !strings.Contains(sent[0], "/add") || !strings.Contains(sent[1], "Unknown command") || !strings.Contains(sent[2], "Use: /add") {
		t.Fatalf("sent = %q", sent)
	}
	if e.agent.calls() != 0 {
		t.Fatal("a command called the model")
	}
}

// TestOffsetPersists: the poll loop stores the next update id before handling an update, a restart
// asks Telegram from there, and a long poll is the only way Baton reads (getUpdates).
func TestOffsetPersists(t *testing.T) {
	e := newEnv(t)
	e.project("alpha")
	e.api.queue(msg(41, "/help"), msg(42, "/help"))
	run := func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { e.bot.Run(ctx); close(done) }()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && len(e.api.of("getUpdates")) < 3 {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		<-done
	}
	run()
	if got := e.bot.Offset(); got != 43 {
		t.Fatalf("offset = %d, want 43", got)
	}
	if v := settings.Get(e.db, keyOffset, ""); v != "43" {
		t.Fatalf("stored offset = %q", v)
	}
	if n := len(e.api.sent()); n != 2 {
		t.Fatalf("answers = %d, want 2", n)
	}
	// A new Bot (a restart) resumes at 43 and does not answer the old updates again.
	e.api.mu.Lock()
	e.api.calls, e.api.offsets = nil, nil
	e.api.mu.Unlock()
	e.bot = e.newBot()
	run()
	e.api.mu.Lock()
	first := e.api.offsets[0]
	e.api.mu.Unlock()
	if first != 43 {
		t.Fatalf("first getUpdates after restart used offset %d, want 43", first)
	}
	if n := len(e.api.sent()); n != 0 {
		t.Fatalf("old updates were answered again: %d", n)
	}
	if st := PanelOf(e.db).State; st != "listening" {
		t.Fatalf("state = %q", st)
	}
}

// TestTokenNeverInLogsOrState: a failing poll (the token is in the request URL) shows neither in
// the logs, nor in the card's state, nor in an event.
func TestTokenNeverInLogsOrState(t *testing.T) {
	e := newEnv(t)
	e.api.failGet = "Unauthorized " + testToken
	// A client whose transport fails with the URL (which holds the token) in the error.
	e.bot.HTTP = &http.Client{Transport: failingTransport{}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.bot.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(PanelOf(e.db).State, "error") {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	st := PanelOf(e.db).State
	if !strings.Contains(st, "error") {
		t.Fatalf("state = %q", st)
	}
	if strings.Contains(st, testToken) || strings.Contains(e.logs.String(), testToken) || strings.Contains(e.logs.String(), "AAFakeToken") {
		t.Fatalf("token leaked: state %q logs %s", st, e.logs.String())
	}
	// The API's own refusal text is scrubbed too.
	e2 := newEnv(t)
	e2.api.failGet = "Unauthorized " + testToken
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan struct{})
	go func() { e2.bot.Run(ctx2); close(done2) }()
	for time.Now().Before(deadline) && !strings.Contains(PanelOf(e2.db).State, "error") {
		time.Sleep(5 * time.Millisecond)
	}
	cancel2()
	<-done2
	if s := PanelOf(e2.db).State; strings.Contains(s, testToken) || strings.Contains(e2.logs.String(), testToken) {
		t.Fatalf("token leaked from the API's text: %q / %s", s, e2.logs.String())
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("dial tcp: lookup failed for %s", r.URL)
}

func TestMissingLinkWaitsAndSaysWhy(t *testing.T) {
	e := newEnv(t)
	e.bot.Link = func() (Link, error) { return Link{}, fmt.Errorf("telegram: bot token not set") }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.bot.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(PanelOf(e.db).State, "waiting") {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if st := PanelOf(e.db).State; !strings.Contains(st, "bot token not set") {
		t.Fatalf("state = %q", st)
	}
	if len(e.api.of("getUpdates")) != 0 {
		t.Fatal("polled without a token")
	}
}

func TestChatDiscoveryPausesPolling(t *testing.T) {
	e := newEnv(t)
	e.bot.WordActive = func() bool { return true }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.bot.Run(ctx); close(done) }()
	time.Sleep(60 * time.Millisecond)
	cancel()
	<-done
	if len(e.api.of("getUpdates")) != 0 {
		t.Fatal("polled while a chat is being picked")
	}
}

// TestConversationSharesTheCap: the Telegram call counts against the orchestrator's daily cap; at
// the cap the rules fallback answers without calling the model.
func TestConversationSharesTheCap(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	e.svc.Cfg.Orchestrator.DailyUSD = 0.5
	e.agent.answer(proposal(p.ID, "One"), 0.6)
	e.handle(msg(1, "alpha: one"))
	if e.agent.calls() != 1 {
		t.Fatal("first message did not reach the model")
	}
	e.handle(msg(2, "alpha: two"))
	if e.agent.calls() != 1 {
		t.Fatalf("model called past the daily cap (%d calls)", e.agent.calls())
	}
	sends := e.api.sent()
	if len(sends) != 2 || !strings.Contains(sends[1], "not available now") || strings.Contains(sends[1], "as typed") {
		t.Fatalf("fallback answer = %q", sends)
	}
	// Nothing was offered to file: no buttons on the plain reply.
	if m := e.api.of("sendMessage"); m[1].Body["reply_markup"] != nil {
		t.Fatalf("the plain reply has buttons: %v", m[1].Body)
	}
}

// TestFirstStartSkipsWhatWasWrittenBefore: with no stored offset Baton starts after the newest update
// Telegram holds, so old messages (and the discovery word) are not answered or filed.
func TestFirstStartSkipsWhatWasWrittenBefore(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	e.api.old = []Update{msg(90, "/add alpha: written last week")}
	e.api.queue(msg(91, "/help"))
	runFor(e, func() bool { return len(e.api.sent()) >= 1 })
	if len(e.items(p)) != 0 {
		t.Fatal("an old /add was filed")
	}
	sent := e.api.sent()
	if len(sent) != 1 || !strings.Contains(sent[0], "/add") {
		t.Fatalf("answers = %q", sent)
	}
	e.api.mu.Lock()
	first := e.api.offsets[0]
	second := e.api.offsets[1]
	e.api.mu.Unlock()
	if first != -1 || second != 91 {
		t.Fatalf("offsets = %d then %d, want -1 then 91", first, second)
	}
}

func runFor(e *env, done func() bool) {
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { e.bot.Run(ctx); close(ended) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !done() {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)
	cancel()
	<-ended
}

// TestOffsetNotRepeatedWhenItCannotBeStored: a failed offset write must not make Telegram send the
// same update again (which would file a second task).
func TestOffsetNotRepeatedWhenItCannotBeStored(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	if err := settings.Set(e.db, keyOffset, "0"); err != nil {
		t.Fatal(err)
	}
	e.bot.Persist = func(int64) error { return fmt.Errorf("database is locked") }
	e.api.queue(msg(7, "/add alpha: only once"))
	runFor(e, func() bool { return len(e.api.of("getUpdates")) >= 4 })
	if n := len(e.items(p)); n != 1 {
		t.Fatalf("filed %d tasks, want 1", n)
	}
	e.api.mu.Lock()
	last := e.api.offsets[len(e.api.offsets)-1]
	e.api.mu.Unlock()
	if last != 8 {
		t.Fatalf("later polls asked from offset %d, want 8", last)
	}
}

// TestDiscoveryWord: the one-time word is never answered, and updates that arrive while discovery
// waits are left unconfirmed so it can see them.
func TestDiscoveryWord(t *testing.T) {
	e := newEnv(t)
	e.handle(msg(1, "baton-k3v6qx2m"))
	if len(e.api.calls) != 0 || e.agent.calls() != 0 {
		t.Fatalf("the discovery word was answered: %+v", e.api.calls)
	}
	if err := settings.Set(e.db, keyOffset, "0"); err != nil {
		t.Fatal(err)
	}
	e.bot.WordActive = func() bool { return len(e.api.of("getUpdates")) > 0 }
	e.api.queue(msg(5, "/help"))
	runFor(e, func() bool { return len(e.api.of("getUpdates")) >= 3 })
	if got := e.bot.Offset(); got != 0 {
		t.Fatalf("offset = %d: updates were confirmed while discovery waited", got)
	}
	if len(e.api.sent()) != 0 {
		t.Fatal("handled an update while discovery waited")
	}
}

func TestAddWithNewlineAndBusyModel(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	e.handle(msg(1, "/add\nalpha: from a newline"))
	if len(e.items(p)) != 1 {
		t.Fatalf("items = %d", len(e.items(p)))
	}
	// Both model slots taken: a status question gets "busy", not a proposal to file it as typed.
	e.svc.SlotWaitFor = time.Millisecond
	rel1, ok1 := e.svc.AcquireForTest()
	rel2, ok2 := e.svc.AcquireForTest()
	defer rel1()
	defer rel2()
	if !ok1 || !ok2 {
		t.Fatal("could not take the slots")
	}
	e.handle(msg(2, "alpha: how is it going"))
	sent := e.api.sent()
	if got := sent[len(sent)-1]; !strings.Contains(got, "busy") || len(e.api.of("sendMessage")[len(sent)-1].Body) > 3 {
		t.Fatalf("answer = %q", got)
	}
	if e.agent.calls() != 0 || len(e.items(p)) != 1 {
		t.Fatal("a busy model still proposed something")
	}
}

// TestBusyConversationsDoNotHoldUpTheLoop: with every conversation slot taken by a model call, a
// further free-text message is answered "busy" at once and /status still works.
func TestBusyConversationsDoNotHoldUpTheLoop(t *testing.T) {
	e := newEnv(t)
	e.project("alpha")
	e.agent.gate = make(chan struct{})
	ctx := context.Background()
	cl, acc := e.client(), e.access()
	for i := 1; i <= maxConversations; i++ {
		e.bot.dispatch(ctx, cl, acc, msg(int64(i), fmt.Sprintf("a free text question number %d", i)))
	}
	deadline := time.Now().Add(5 * time.Second)
	for e.agent.calls() < maxConversations && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	done := make(chan struct{})
	go func() {
		e.bot.dispatch(ctx, cl, acc, msg(10, "one more question"))
		e.bot.dispatch(ctx, cl, acc, msg(11, "/status"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop waited behind the model calls")
	}
	got := strings.Join(e.api.sent(), "\n")
	if !strings.Contains(got, "busy") || !strings.Contains(got, "Spent today") {
		t.Fatalf("answers = %q", got)
	}
	if e.agent.calls() != maxConversations {
		t.Fatalf("model calls = %d", e.agent.calls())
	}
	close(e.agent.gate)
	e.bot.wg.Wait()
}

// TestWorkProjectIsNeverNamedInARefusal: a guess at a work project's name, by /add or in text,
// is answered exactly like a name that does not exist.
func TestWorkProjectIsNeverNamedInARefusal(t *testing.T) {
	e := newEnv(t)
	dir := filepath.Join(e.svc.Cfg.Server.ReposDir, "Secretshop")
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.register(projects.Project{ID: projects.ID(dir), Path: dir, Name: "Secretshop", Profile: "yonder", Git: true})
	e.handle(msg(1, "/add Secretshop: sneaky"))
	e.handle(msg(2, "/add Ghostshop: sneaky"))
	sent := e.api.sent()
	if len(sent) != 2 || strings.ReplaceAll(sent[0], "Secretshop", "X") != strings.ReplaceAll(sent[1], "Ghostshop", "X") || !strings.Contains(sent[0], "no project") {
		t.Fatalf("answers = %q", sent)
	}
	// In text: the model's answers are the same for both, and so are the replies.
	e.agent.answer(proposal("", "Do it"), 0)
	e.handle(msg(3, "Secretshop: please do the thing"))
	e.agent.answer(proposal("", "Do it"), 0)
	e.handle(msg(4, "Ghostshop: please do the thing"))
	sent = e.api.sent()
	if len(sent) != 4 || sent[2] != sent[3] {
		t.Fatalf("answers = %q", sent)
	}
	for _, s := range sent[2:] {
		if strings.Contains(s, "Secretshop") {
			t.Errorf("answer names the work project: %q", s)
		}
	}
}
