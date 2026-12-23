package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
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
	"baton/internal/gitsync"
	"baton/internal/projects"
	"baton/internal/restrict"
	"baton/internal/state"
)

// TestMain isolates HOME: the backlog lock files and the brain's lock dir live under it.
func TestMain(m *testing.M) {
	gitenvtest.DropInjectedConfig()
	home, err := os.MkdirTemp("", "orchestrator-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_ = os.Setenv("HOME", home)
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

// fakeAgent answers with scripted texts and records every call.
type fakeAgent struct {
	mu      sync.Mutex
	replies []AgentResult
	err     error
	prompts []string
	models  []string
	caps    []float64
	block   chan struct{} // when set, the call waits for it
}

func (f *fakeAgent) call(_ context.Context, model, prompt string, maxUSD float64) (AgentResult, error) {
	f.mu.Lock()
	f.prompts = append(f.prompts, prompt)
	f.models = append(f.models, model)
	f.caps = append(f.caps, maxUSD)
	block := f.block
	var r AgentResult
	if len(f.replies) > 0 {
		r, f.replies = f.replies[0], f.replies[1:]
	}
	err := f.err
	f.mu.Unlock()
	if block != nil {
		<-block
	}
	return r, err
}

func (f *fakeAgent) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.prompts)
}

func (f *fakeAgent) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prompts[len(f.prompts)-1]
}

// fakeCreator records what a new project would be made of.
type fakeCreator struct {
	got  []gitsync.NewProject
	err  error
	svc  *Service
	warn []string
}

func (c *fakeCreator) CreateProject(_ context.Context, np gitsync.NewProject) (gitsync.CreatedProject, error) {
	c.got = append(c.got, np)
	if c.err != nil {
		return gitsync.CreatedProject{}, c.err
	}
	dir := filepath.Join(c.svc.Cfg.Server.ReposDir, np.Name)
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		return gitsync.CreatedProject{}, err
	}
	p := projects.Project{ID: projects.ID(dir), Path: dir, Name: np.Name, Profile: "private", Git: true, Track: projects.TrackTracked}
	if _, err := projects.Sync(c.svc.DB, []projects.Project{p}); err != nil {
		return gitsync.CreatedProject{}, err
	}
	if err := projects.SetTrack(c.svc.DB, p.ID, projects.TrackTracked); err != nil {
		return gitsync.CreatedProject{}, err
	}
	// gitsync's CreateProject registers a new project homed on the server with its agents held
	if _, err := c.svc.DB.Exec(`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES (?, 'server', 1)`, p.ID); err != nil {
		return gitsync.CreatedProject{}, err
	}
	return gitsync.CreatedProject{ProjectID: p.ID, Dir: dir, Repo: "baton/" + np.Name, CloneURL: "ssh://git@forgejo/baton/" + np.Name + ".git", Warnings: c.warn}, nil
}

type queued struct {
	device, key, kind string
	payload           json.RawMessage
}

type fakeSat struct {
	cmds []queued
	err  error
}

func (f *fakeSat) QueueCommand(device, key, kind string, payload any) (string, bool, error) {
	if f.err != nil {
		return "", false, f.err
	}
	b, _ := json.Marshal(payload)
	f.cmds = append(f.cmds, queued{device, key, kind, b})
	return fmt.Sprintf("c-%d", len(f.cmds)), false, nil
}

// env is a server-role Service over temp state, repos and vault.
type env struct {
	t       *testing.T
	s       *Service
	db      *state.DB
	agent   *fakeAgent
	creator *fakeCreator
	sat     *fakeSat
	vault   string
	runs    []string
	runErr  error
	now     time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	e := &env{t: t, db: db, agent: &fakeAgent{}, sat: &fakeSat{}, vault: filepath.Join(dir, "vault"),
		now: time.Date(2026, 12, 19, 12, 0, 0, 0, time.Local)}
	if err := os.MkdirAll(e.vault, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.WorkProfileName, cfg.RestrictedTerms = "yonder", []string{"yonder"} // the owner's setup: every rule below holds for it
	cfg.Role = config.RoleServer
	cfg.Server.ReposDir = filepath.Join(dir, "repos")
	cfg.VaultPath = e.vault
	v := brain.Open(e.vault, filepath.Join(dir, "locks"))
	v.LockDir = filepath.Join(dir, "locks")
	e.s = &Service{DB: db, Cfg: cfg, Vault: v, Agent: e.agent.call, Now: func() time.Time { return e.now },
		Actions: actions.Deps{DB: db}, Sat: e.sat,
		Run: func(_ context.Context, pid, id string) (string, error) {
			if e.runErr != nil {
				return "", e.runErr
			}
			e.runs = append(e.runs, pid+"/"+id)
			return "run-1", nil
		}}
	e.creator = &fakeCreator{svc: e.s}
	e.s.Projects = e.creator
	return e
}

// project registers a tracked git project with the given open item titles.
func (e *env) project(name string, open ...string) projects.Project {
	e.t.Helper()
	dir := filepath.Join(e.s.Cfg.Server.ReposDir, name)
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		e.t.Fatal(err)
	}
	p := projects.Project{ID: projects.ID(dir), Path: dir, Name: name, Profile: "private", Git: true}
	if _, err := projects.Sync(e.db, []projects.Project{p}); err != nil {
		e.t.Fatal(err)
	}
	if err := projects.SetTrack(e.db, p.ID, projects.TrackTracked); err != nil {
		e.t.Fatal(err)
	}
	p.Track = projects.TrackTracked
	for _, title := range open {
		if _, err := actions.Add(actions.Deps{DB: e.db}, p, backlog.Item{Kind: backlog.KindTask, Title: title, Status: backlog.Ready}); err != nil {
			e.t.Fatal(err)
		}
	}
	return p
}

// satRow stores a satellite report.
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

// macProject reports a Mac project with uploads on and one open item.
func (e *env) macProject(device, local, name, item string) string {
	e.satRow(device, "project", local, map[string]any{"project_id": local, "name": name, "profile": "private", "upload": true})
	e.satRow(device, "item", local+"/T-1", map[string]any{"project_id": local, "id": "T-1", "title": item, "status": "Ready"})
	return device + "." + local
}

// pseudonym reports a Yonder project with uploads off: totals only.
func (e *env) pseudonym(device, pseudo string) string {
	e.satRow(device, "totals", pseudo, map[string]any{"project_id": pseudo, "project": "Secret Real Name", "day": "2026-12-18"})
	return device + "." + pseudo
}

// answer scripts the model's next reply.
func (e *env) answer(text string, usd float64) {
	e.agent.mu.Lock()
	defer e.agent.mu.Unlock()
	e.agent.replies = append(e.agent.replies, AgentResult{Text: text, USD: usd})
}

func (e *env) ask(text, projectID string) Exchange {
	e.t.Helper()
	x, err := e.s.Propose(context.Background(), text, projectID)
	if err != nil {
		e.t.Fatalf("Propose(%q): %v", text, err)
	}
	return x
}

// out builds a model answer.
func out(project string, tasks ...string) string {
	var ts []string
	for _, t := range tasks {
		ts = append(ts, fmt.Sprintf(`{"title":%q,"size":"m","body":"done when it works","after_previous":false}`, t))
	}
	pid := "null"
	if project != "" {
		pid = fmt.Sprintf("%q", project)
	}
	return fmt.Sprintf(`{"reply":"Filing it.","project_id":%s,"new_project":null,"tasks":[%s],"start":false,"confidence":0.9,"alternatives":[]}`, pid, strings.Join(ts, ","))
}

func readItems(t *testing.T, p projects.Project) []*backlog.Item {
	t.Helper()
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		t.Fatal(err)
	}
	return doc.Items()
}

// insertTest stores a message without going through Propose.
func (s *Service) insertTest(t *testing.T, role, text string) {
	t.Helper()
	if _, err := s.insert(Message{Thread: s.Thread(), Role: role, Text: text}); err != nil {
		t.Fatal(err)
	}
}

func backlogItem(title string) backlog.Item {
	return backlog.Item{Kind: backlog.KindTask, Title: title, Status: backlog.Ready}
}

// testPol is the owner's setup (work profile "yonder", restricted term "yonder"); the rules the tests
// check hold for it exactly as before. acmePol and noPol are other setups for the same rules.
var (
	testPol = restrict.New("yonder", true, []string{"yonder"})
	acmePol = restrict.New("acme", true, []string{"acme"})
	noPol   = restrict.New("work", false, nil)
)
