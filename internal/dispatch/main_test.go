package dispatch

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/gitenv/gitenvtest"
	"baton/internal/projects"
	"baton/internal/state"
)

// TestMain isolates HOME (backlog lock files) and git's global/system config
// (the owner's hooksPath and signing must not leak into the temp repos).
func TestMain(m *testing.M) {
	gitenvtest.DropInjectedConfig()
	home, err := os.MkdirTemp("", "dispatch-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	// A global identity, so Baton's own commits (gitident.Resolve) find one.
	gitconfig := filepath.Join(home, "gitconfig")
	if err := os.WriteFile(gitconfig, []byte("[user]\n\tname = Test\n\temail = test@example.invalid\n[maintenance]\n\tauto = false\n[gc]\n\tauto = 0\n"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for k, v := range map[string]string{
		"HOME": home, "GIT_CONFIG_GLOBAL": gitconfig, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "Test", "GIT_AUTHOR_EMAIL": "test@example.invalid",
		"GIT_COMMITTER_NAME": "Test", "GIT_COMMITTER_EMAIL": "test@example.invalid",
	} {
		_ = os.Setenv(k, v)
	}
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

var day = time.Date(2026, 12, 18, 10, 0, 0, 0, time.Local)

type fixture struct {
	t    *testing.T
	db   *state.DB
	cfg  config.Config
	dir  string
	proj map[string]projects.Project
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.Dispatch.TimeZone = "Local"  // the tests' clock (day) is in the machine's zone
	cfg.Dispatch.ProjectDailyUSD = 0 // the per-project cap has its own tests (budget_test.go)
	return &fixture{t: t, db: db, cfg: cfg, dir: dir, proj: map[string]projects.Project{}}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repo creates a git repo with BACKLOG.md and registers it as a project.
func (f *fixture) repo(name string, track int, backlogMD string) projects.Project {
	f.t.Helper()
	p := filepath.Join(f.dir, "repos", name)
	if err := os.MkdirAll(p, 0o755); err != nil {
		f.t.Fatal(err)
	}
	git(f.t, p, "init", "-q", "-b", "main")
	git(f.t, p, "remote", "add", "origin", "https://example.invalid/"+name+".git")
	if err := os.WriteFile(filepath.Join(p, "BACKLOG.md"), []byte(backlogMD), 0o644); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p, "README.md"), []byte("# "+name+"\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	git(f.t, p, "add", "-A")
	git(f.t, p, "commit", "-q", "-m", "init")
	pr := projects.Project{ID: projects.ID(p), Path: p, Name: name, Profile: "private", Git: true, Track: track}
	if _, err := projects.Sync(f.db, []projects.Project{pr}); err != nil {
		f.t.Fatal(err)
	}
	if err := projects.SetTrack(f.db, pr.ID, track); err != nil {
		f.t.Fatal(err)
	}
	f.proj[name] = pr
	return pr
}

func (f *fixture) item(p projects.Project, id string) backlog.Item {
	f.t.Helper()
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		f.t.Fatal(err)
	}
	it := doc.Find(id)
	if it == nil {
		f.t.Fatalf("no item %s", id)
	}
	return *it
}

func note(it backlog.Item, key string) string {
	for _, n := range it.Notes {
		if n.Key == key {
			return n.Text
		}
	}
	return ""
}

func backlogMD(items ...string) string {
	return "# Backlog\n\n## Needs decision\n\n## Ready\n\n" + strings.Join(items, "\n") + "\n\n## In progress\n\n## In review\n\n## Blocked\n\n## Done\n"
}

// fakeRunner records specs and runs fn.
type fakeRunner struct {
	mu    sync.Mutex
	specs []RunSpec
	fn    func(ctx context.Context, s RunSpec) RunResult
}

func (r *fakeRunner) Run(ctx context.Context, s RunSpec) RunResult {
	r.mu.Lock()
	r.specs = append(r.specs, s)
	r.mu.Unlock()
	if s.OnStart != nil {
		s.OnStart(os.Getpid())
	}
	if r.fn == nil {
		return RunResult{}
	}
	return r.fn(ctx, s)
}

func (r *fakeRunner) Specs() []RunSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]RunSpec(nil), r.specs...)
}

// commitRunner writes a file in the worktree and commits it.
func commitRunner(t *testing.T) *fakeRunner {
	return &fakeRunner{fn: func(_ context.Context, s RunSpec) RunResult {
		name := filepath.Join(s.Worktree, "work-"+s.RunID+".txt")
		if err := os.WriteFile(name, []byte("done\n"), 0o644); err != nil {
			return RunResult{Err: err}
		}
		for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", "agent work"}} {
			cmd := exec.Command("git", append([]string{"-C", s.Worktree}, args...)...)
			cmd.Env = s.Env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("fake agent git %v: %v %s", args, err, out)
				return RunResult{Err: err}
			}
		}
		return RunResult{USD: 1.25, Summary: "Added the thing.\nVerified with go test."}
	}}
}

func (f *fixture) dispatcher(r Runner, pass bool) *Dispatcher {
	return &Dispatcher{
		DB:     f.db,
		Cfg:    f.cfg,
		Runner: func(string) Runner { return r },
		Check: func(context.Context, string) (bool, string) {
			if pass {
				return true, "ok   go test"
			}
			return false, "FAIL go test"
		},
		Now: func() time.Time { return day },
	}
}

func (f *fixture) insertRun(id, projectID, itemID, tool, state string, started time.Time, usd float64, pid int) {
	f.t.Helper()
	_, err := f.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, usd, cap_usd, pid)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, projectID, itemID, tool, "m", "m", "baton/x", "main", "/nonexistent", state, started.Unix(), usd, 8.0, pid)
	if err != nil {
		f.t.Fatal(err)
	}
}

// sleeper starts `sleep 60`, in its own process group when leader (like an
// agent), and kills it at cleanup.
func sleeper(t *testing.T, leader bool) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: leader}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
	})
	return cmd
}
