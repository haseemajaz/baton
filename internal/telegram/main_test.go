package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/gitenv/gitenvtest"
	"baton/internal/orchestrator"
	"baton/internal/projects"
	"baton/internal/state"
)

const (
	testToken = "123456789:AAFakeTokenForTestsOnly_0123456789abcdef"
	testChat  = int64(4242)
	testUser  = int64(4242)
)

// TestMain isolates HOME: the backlog lock files and the brain's lock dir live under it.
func TestMain(m *testing.M) {
	gitenvtest.DropInjectedConfig()
	home, err := os.MkdirTemp("", "telegram-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_ = os.Setenv("HOME", home)
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

// call is one request the fake Bot API got.
type call struct {
	Method string
	Body   map[string]any
}

// fakeAPI is a Telegram Bot API on httptest: getUpdates serves queued batches, everything else is
// recorded.
type fakeAPI struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	calls   []call
	batches [][]Update
	offsets []int64
	nextMsg int64
	failGet string   // when set, getUpdates answers 500 with this description
	old     []Update // what offset -1 returns: updates from before Baton listened
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{t: t, nextMsg: 100}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(parts) != 2 || parts[0] != "bot"+testToken {
		http.Error(w, `{"ok":false,"error_code":404,"description":"Not Found"}`, http.StatusNotFound)
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.calls = append(f.calls, call{Method: parts[1], Body: body})
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch parts[1] {
	case "getUpdates":
		f.mu.Lock()
		if off, ok := body["offset"].(float64); ok {
			f.offsets = append(f.offsets, int64(off))
			if off < 0 { // the first start's look at the newest update: the fake has nothing older
				f.mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": f.old})
				return
			}
		}
		fail := f.failGet
		var batch []Update
		if len(f.batches) > 0 {
			batch, f.batches = f.batches[0], f.batches[1:]
		}
		f.mu.Unlock()
		if fail != "" {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": 500, "description": fail})
			return
		}
		if len(batch) == 0 {
			time.Sleep(10 * time.Millisecond)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": batch})
	case "sendMessage":
		f.mu.Lock()
		f.nextMsg++
		id := f.nextMsg
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": id}})
	default:
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}
}

func (f *fakeAPI) queue(us ...Update) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batches = append(f.batches, us)
}

// of returns the recorded calls of a method.
func (f *fakeAPI) of(method string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []call
	for _, c := range f.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// sent returns the texts of the sendMessage calls.
func (f *fakeAPI) sent() []string {
	var out []string
	for _, c := range f.of("sendMessage") {
		out = append(out, fmt.Sprint(c.Body["text"]))
	}
	return out
}

// fakeAgent answers with scripted texts and records every prompt and model.
type fakeAgent struct {
	mu      sync.Mutex
	replies []orchestrator.AgentResult
	prompts []string
	models  []string
	// gate, when set, holds every call until it is closed.
	gate chan struct{}
}

func (a *fakeAgent) call(_ context.Context, model, prompt string, _ float64) (orchestrator.AgentResult, error) {
	a.mu.Lock()
	a.prompts = append(a.prompts, prompt)
	a.models = append(a.models, model)
	gate := a.gate
	a.mu.Unlock()
	if gate != nil {
		<-gate
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var r orchestrator.AgentResult
	if len(a.replies) > 0 {
		r, a.replies = a.replies[0], a.replies[1:]
	}
	return r, nil
}

func (a *fakeAgent) answer(text string, usd float64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.replies = append(a.replies, orchestrator.AgentResult{Text: text, USD: usd})
}

func (a *fakeAgent) calls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.prompts)
}

func (a *fakeAgent) lastPrompt() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.prompts) == 0 {
		return ""
	}
	return a.prompts[len(a.prompts)-1]
}

// env is a server-role Bot over temp state, repos and a fake Bot API.
type env struct {
	t     *testing.T
	db    *state.DB
	svc   *orchestrator.Service
	bot   *Bot
	api   *fakeAPI
	agent *fakeAgent
	now   time.Time
	logs  *syncBuf
	log   *slog.Logger
}

type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// ownerPolicy is the restriction policy of the owner's own configuration: work profile and restricted
// term "yonder".
var ownerPolicy = config.Config{WorkProfileName: "yonder", RestrictedTerms: []string{"yonder"}}.Policy()

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	e := &env{t: t, db: db, api: newFakeAPI(t), agent: &fakeAgent{}, now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.Local), logs: &syncBuf{}}
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.WorkProfileName, cfg.RestrictedTerms, cfg.OwnerHandle = "yonder", []string{"yonder"}, "alex" // the owner's own configuration
	cfg.Server.ReposDir = filepath.Join(dir, "repos")
	cfg.VaultPath = filepath.Join(dir, "vault")
	if err := os.MkdirAll(cfg.VaultPath, 0o755); err != nil {
		t.Fatal(err)
	}
	v := brain.Open(cfg.VaultPath, filepath.Join(dir, "locks"))
	v.LockDir = filepath.Join(dir, "locks")
	e.svc = &orchestrator.Service{DB: db, Cfg: cfg, Vault: v, Agent: e.agent.call, Now: func() time.Time { return e.now },
		Actions: actions.Deps{DB: db}}
	log := slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.log = log
	e.bot = e.newBot()
	return e
}

// newBot makes a Bot like the one serve wires, against the fake API.
func (e *env) newBot() *Bot {
	return &Bot{DB: e.db, Svc: e.svc, Facts: FactsSource{DB: e.db, Svc: e.svc, Cfg: e.svc.Cfg, Now: func() time.Time { return e.now }},
		Link: func() (Link, error) { return Link{Token: testToken, Chat: testChat, User: testUser}, nil },
		Base: e.api.srv.URL, HTTP: e.api.srv.Client(), Host: "baton.example.test", Log: e.log, Now: func() time.Time { return e.now },
		PollSeconds: 1, Wait: func(context.Context, time.Duration) { time.Sleep(5 * time.Millisecond) }}
}

func (e *env) client() *Client {
	return &Client{Token: testToken, Base: e.api.srv.URL, HTTP: e.api.srv.Client(), Host: "baton.example.test"}
}

func (e *env) access() Access { return Access{Chat: testChat, User: testUser} }

// project registers a tracked git project with the given Ready tasks.
func (e *env) project(name string, titles ...string) projects.Project {
	e.t.Helper()
	dir := filepath.Join(e.svc.Cfg.Server.ReposDir, name)
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		e.t.Fatal(err)
	}
	p := projects.Project{ID: projects.ID(dir), Path: dir, Name: name, Profile: "private", Git: true}
	return e.register(p, titles...)
}

func (e *env) register(p projects.Project, titles ...string) projects.Project {
	e.t.Helper()
	if _, err := projects.Sync(e.db, []projects.Project{p}); err != nil {
		e.t.Fatal(err)
	}
	if err := projects.SetTrack(e.db, p.ID, projects.TrackTracked); err != nil {
		e.t.Fatal(err)
	}
	p.Track = projects.TrackTracked
	for _, title := range titles {
		if _, err := actions.Add(actions.Deps{DB: e.db}, p, backlog.Item{Kind: backlog.KindTask, Title: title, Status: backlog.Ready}); err != nil {
			e.t.Fatal(err)
		}
	}
	return p
}

func (e *env) items(p projects.Project) []*backlog.Item {
	e.t.Helper()
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		e.t.Fatal(err)
	}
	return doc.Items()
}

// msg is a text message from the right chat and user.
func msg(id int64, text string) Update {
	return Update{UpdateID: id, Message: &Message{MessageID: id, From: &User{ID: testUser}, Chat: Chat{ID: testChat, Type: "private"}, Text: text}}
}

// press is a button press on the bot's message 7 from the right chat and user.
func press(id int64, data string) Update {
	return Update{UpdateID: id, CallbackQuery: &Callback{ID: fmt.Sprintf("cb-%d", id), From: User{ID: testUser},
		Message: &Message{MessageID: 7, Chat: Chat{ID: testChat, Type: "private"}}, Data: data}}
}

func (e *env) handle(u Update) {
	e.t.Helper()
	e.bot.Handle(context.Background(), e.client(), e.access(), u)
}

// proposal is a model answer proposing tasks under a project id.
func proposal(projectID string, titles ...string) string {
	var ts []string
	for _, t := range titles {
		ts = append(ts, fmt.Sprintf(`{"title":%q,"size":"s","body":"done when it works","after_previous":false}`, t))
	}
	pid := "null"
	if projectID != "" {
		pid = fmt.Sprintf("%q", projectID)
	}
	return fmt.Sprintf(`{"reply":"I would file this.","project_id":%s,"new_project":null,"tasks":[%s],"start":true,"confidence":0.9,"alternatives":[]}`, pid, strings.Join(ts, ","))
}

// satRow stores a satellite report (the device is created and last seen now).
func (e *env) satRow(device, kind, key string, payload any) {
	e.t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT OR IGNORE INTO devices (id, name, token_hash, created, last_seen, revoked) VALUES (?, 'Mac', 'x', 1, ?, 0)`,
		device, e.now.Unix()); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT OR REPLACE INTO sat_state (device, kind, key, payload, updated) VALUES (?, ?, ?, ?, ?)`,
		device, kind, key, string(b), e.now.Unix()); err != nil {
		e.t.Fatal(err)
	}
}

// satMac reports a Mac project with one open item.
func (e *env) satMac(device, local, name, profile string, upload bool, itemID, item string) {
	e.t.Helper()
	e.satRow(device, "project", local, map[string]any{"project_id": local, "name": name, "profile": profile, "upload": upload})
	e.satRow(device, "item", local+"/"+itemID, map[string]any{"project_id": local, "id": itemID, "title": item, "status": "Ready"})
}

// satTotals reports a work project with uploads off: only a pseudonym and totals are known.
func (e *env) satTotals(device, pseudo, realName string) {
	e.t.Helper()
	e.satRow(device, "totals", pseudo, map[string]any{"project_id": pseudo, "project": realName, "day": "2026-12-19"})
}
