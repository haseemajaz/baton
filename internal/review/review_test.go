package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/gate"
	"baton/internal/gitenv/gitenvtest"
	"baton/internal/gitident"
	"baton/internal/projects"
	"baton/internal/state"
)

func TestMain(m *testing.M) {
	gitenvtest.DropInjectedConfig()
	home, err := os.MkdirTemp("", "review-home-")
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

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// agent commits files (path -> content) in the worktree.
type agent map[string]string

func (a agent) Run(_ context.Context, s dispatch.RunSpec) dispatch.RunResult {
	for name, body := range a {
		p := filepath.Join(s.Worktree, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			return dispatch.RunResult{Err: err}
		}
	}
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", "agent work"}} {
		cmd := exec.Command("git", append([]string{"-C", s.Worktree}, args...)...)
		cmd.Env = s.Env
		if out, err := cmd.CombinedOutput(); err != nil {
			return dispatch.RunResult{Err: fmt.Errorf("%w %s", err, out)}
		}
	}
	return dispatch.RunResult{USD: 2.5, Summary: "Added the feature.\nVerified with go test."}
}

type fixture struct {
	deps  Deps
	proj  projects.Project
	vault string
	d     *dispatch.Dispatcher
}

// setup runs T-1 through the dispatcher with agent a, so it ends In review.
func setup(t *testing.T, a agent) fixture { return setupWith(t, a, nil) }

// remoteAgent plays the server role's runner: it clones Baton's repo into
// home/work/<run>, lets a commit there, bundles the branch and leaves the
// clone in place (Baton must never touch it).
type remoteAgent struct {
	t    *testing.T
	a    agent
	home string
}

func (r remoteAgent) Run(_ context.Context, req dispatch.RemoteRequest) (dispatch.RemoteResult, error) {
	work := filepath.Join(r.home, "work", req.RunID, "repo")
	if err := os.MkdirAll(filepath.Join(r.home, "out"), 0o755); err != nil {
		return dispatch.RemoteResult{}, err
	}
	git(r.t, r.home, "clone", "-q", "--no-hardlinks", req.Repo, work)
	git(r.t, work, "checkout", "-q", "-b", req.Branch, req.StartSHA)
	res := r.a.Run(context.Background(), dispatch.RunSpec{Worktree: work})
	out := filepath.Join(r.home, "out", req.RunID+".bundle")
	git(r.t, work, "bundle", "create", "-q", out, "refs/heads/"+req.Branch, "^"+req.StartSHA)
	return dispatch.RemoteResult{USD: res.USD, Summary: res.Summary, Bundle: out, LogDir: filepath.Join(r.home, "logs", req.RunID),
		Gate: &dispatch.RemoteGate{Tip: git(r.t, work, "rev-parse", "refs/heads/"+req.Branch), Results: []gate.Result{{Check: "go-test", OK: true, Blocking: true}}}}, nil
}

// Features: the runner of the same build (the web policy travels with the egress feature).
func (remoteAgent) Features(context.Context) ([]string, error) {
	return []string{dispatch.FeatureEgress}, nil
}

func (remoteAgent) Alive(context.Context) ([]string, error) { return nil, nil }
func (remoteAgent) Cancel(context.Context, string) error    { return nil }
func (remoteAgent) Release(context.Context, string) error   { return nil }

func setupWith(t *testing.T, a agent, remote *remoteAgent) fixture {
	return setupBranch(t, a, remote, "main")
}

// setupBranch is setupWith for a repo whose base branch (the branch the main tree is on) is branch.
func setupBranch(t *testing.T, a agent, remote *remoteAgent, branch string) fixture {
	t.Helper()
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "data")
	vault := filepath.Join(dir, "vault")
	if err := os.MkdirAll(filepath.Join(vault, "02_Projects", "Alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, "02_Projects", "Alpha", "Alpha.md"), []byte("---\ntitle: Alpha\nupdated: 2026-12-01\n---\n\n# Alpha\n\n## Status\n\nActive.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(dir, "alpha")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q", "-b", branch)
	md := "# Backlog\n\n## Ready\n\n- [ ] T-1 Add the feature @agent size:s\n\n## In progress\n\n## In review\n\n## Blocked\n\n## Done\n"
	for name, body := range map[string]string{"BACKLOG.md": md, "README.md": "# alpha\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "init")
	p := projects.Project{ID: projects.ID(repo), Path: repo, Name: "alpha", Profile: "private", Git: true, Track: projects.TrackTracked, BrainNote: "02_Projects/Alpha/Alpha.md"}
	if _, err := projects.Sync(db, []projects.Project{p}); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetTrack(db, p.ID, projects.TrackTracked); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetBrainNote(db, p.ID, p.BrainNote); err != nil {
		t.Fatal(err)
	}
	v := brain.Vault{Root: vault, LockDir: filepath.Join(dir, "locks")}
	d := &dispatch.Dispatcher{DB: db, Cfg: cfg, Vault: v, Runner: func(string) dispatch.Runner { return a },
		Check: func(context.Context, string) (bool, string) { return true, "ok   go test" }, Now: func() time.Time { return day }}
	if remote != nil {
		cfg.Role = config.RoleServer
		cfg.Server.AgentHome = remote.home
		d.Cfg, d.Remote, d.Runner, d.Check = cfg, *remote, nil, nil
	}
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	run, err := dispatch.GetRun(db, p.ID, "T-1")
	if err != nil || run.State != dispatch.StateReview {
		t.Fatalf("setup run = %+v %v", run, err)
	}
	return fixture{deps: Deps{DB: db, Cfg: cfg, Vault: v, Now: func() time.Time { return day }}, proj: p, vault: vault, d: d}
}

func (f fixture) item(t *testing.T) backlog.Item {
	t.Helper()
	doc, err := backlog.OpenStore(f.proj.Path).Load()
	if err != nil {
		t.Fatal(err)
	}
	return *doc.Find("T-1")
}

func noteOf(it backlog.Item, key string) string {
	for _, n := range it.Notes {
		if n.Key == key {
			return n.Text
		}
	}
	return ""
}

func (f fixture) run(t *testing.T) dispatch.Run {
	t.Helper()
	r, err := dispatch.GetRun(f.deps.DB, f.proj.ID, "T-1")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestMergeHappyPath(t *testing.T) {
	f := setup(t, agent{"feature.go": "package alpha\n"})
	run := f.run(t)
	if err := Merge(context.Background(), f.deps, f.proj.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	repo := f.proj.Path
	if parents := strings.Fields(git(t, repo, "log", "-1", "--format=%P")); len(parents) != 2 {
		t.Fatalf("HEAD is not a merge commit: %v", parents)
	}
	msg := git(t, repo, "log", "-1", "--format=%B")
	if !strings.HasPrefix(msg, "Merge T-1 Add the feature (baton)") || !strings.Contains(msg, "Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>") {
		t.Fatalf("message = %q", msg)
	}
	committed := git(t, repo, "show", "HEAD:BACKLOG.md")
	if !strings.Contains(committed, "- [x] T-1 Add the feature") || !strings.Contains(committed, "Evidence: merged "+run.Branch+" (2026-12-18)") {
		t.Fatalf("committed BACKLOG.md:\n%s", committed)
	}
	if st := git(t, repo, "status", "--porcelain"); st != "" {
		t.Fatalf("main tree dirty after merge: %q", st)
	}
	if git(t, repo, "show", "HEAD:feature.go") != "package alpha" {
		t.Fatal("agent's file not merged")
	}
	if exists(run.Worktree) || git(t, repo, "branch", "--list", run.Branch) != "" {
		t.Fatal("worktree or branch left behind")
	}
	var n int
	_ = f.deps.DB.QueryRow(`SELECT COUNT(*) FROM worktrees`).Scan(&n)
	if n != 0 {
		t.Fatalf("worktree rows = %d", n)
	}
	if r := f.run(t); r.State != dispatch.StateMerged {
		t.Fatalf("run state = %s", r.State)
	}
	hist, err := os.ReadFile(filepath.Join(f.vault, "02_Projects", "Alpha", "Alpha_History.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "- 2026-12-18 T-1 Add the feature: Added the feature. ($2.50, " + run.Branch + ")"; !strings.Contains(string(hist), "## Agent runs") || !strings.Contains(string(hist), want) {
		t.Fatalf("history note:\n%s\nwant %q", hist, want)
	}
	logs, _ := filepath.Glob(filepath.Join(f.vault, "08_Log", "*", "*.md"))
	if len(logs) != 1 {
		t.Fatalf("log files = %v", logs)
	}
	var op, target, origin string
	if err := f.deps.DB.QueryRow(`SELECT op, target, origin FROM brain_events`).Scan(&op, &target, &origin); err != nil {
		t.Fatal(err)
	}
	if op != "write" || target != "02_Projects/Alpha/Alpha_History.md" || origin != "baton" {
		t.Fatalf("brain event = %s %s %s", op, target, origin)
	}
	// A second run appends to the existing history note.
	if err := appendHistory(f.deps, f.proj, f.item(t), run); err != nil {
		t.Fatal(err)
	}
	hist, _ = os.ReadFile(filepath.Join(f.vault, "02_Projects", "Alpha", "Alpha_History.md"))
	if strings.Count(string(hist), "T-1 Add the feature:") != 2 {
		t.Fatalf("history after second append:\n%s", hist)
	}
}

func TestMergeRefusesDirtyTree(t *testing.T) {
	f := setup(t, agent{"feature.go": "package alpha\n"})
	repo := f.proj.Path
	if err := os.WriteFile(filepath.Join(repo, "x.go"), []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head := git(t, repo, "rev-parse", "HEAD")
	before, _ := os.ReadFile(filepath.Join(repo, "BACKLOG.md"))
	err := Merge(context.Background(), f.deps, f.proj.ID, "T-1")
	if !errors.Is(err, ErrDirtyTree) || !strings.Contains(err.Error(), "x.go") || !strings.Contains(err.Error(), "README.md") ||
		strings.Contains(err.Error(), "BACKLOG.md") {
		t.Fatalf("err = %v", err)
	}
	after, _ := os.ReadFile(filepath.Join(repo, "BACKLOG.md"))
	if string(after) != string(before) || git(t, repo, "rev-parse", "HEAD") != head || f.run(t).State != dispatch.StateReview {
		t.Fatal("dirty-tree merge changed something")
	}
}

func TestMergeConflictAborts(t *testing.T) {
	f := setup(t, agent{"README.md": "# alpha by the agent\n"})
	repo := f.proj.Path
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# alpha by the owner\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "commit", "-q", "-m", "owner", "README.md")
	head := git(t, repo, "rev-parse", "HEAD")
	before, _ := os.ReadFile(filepath.Join(repo, "BACKLOG.md"))
	err := Merge(context.Background(), f.deps, f.proj.ID, "T-1")
	if !errors.Is(err, ErrMergeConflict) || !strings.Contains(err.Error(), "README.md") {
		t.Fatalf("err = %v", err)
	}
	after, _ := os.ReadFile(filepath.Join(repo, "BACKLOG.md"))
	if string(after) != string(before) || f.item(t).Status != backlog.InReview {
		t.Fatalf("BACKLOG.md not restored:\n%s", after)
	}
	if git(t, repo, "rev-parse", "HEAD") != head || exists(filepath.Join(repo, ".git", "MERGE_HEAD")) {
		t.Fatal("merge not aborted")
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "README.md")); string(b) != "# alpha by the owner\n" {
		t.Fatalf("README = %q", b)
	}
	if st := git(t, repo, "status", "--porcelain"); st != "M BACKLOG.md" {
		t.Fatalf("status after abort = %q", st)
	}
}

func TestMergeWrongBranch(t *testing.T) {
	f := setup(t, agent{"feature.go": "package alpha\n"})
	git(t, f.proj.Path, "checkout", "-q", "-b", "other")
	err := Merge(context.Background(), f.deps, f.proj.ID, "T-1")
	if !errors.Is(err, ErrWrongBranch) || !strings.Contains(err.Error(), "main") {
		t.Fatalf("err = %v", err)
	}
}

func TestSendBack(t *testing.T) {
	f := setup(t, agent{"feature.go": "package alpha\n"})
	run := f.run(t)
	if err := SendBack(context.Background(), f.deps, f.proj.ID, "T-1", "  "); err == nil {
		t.Fatal("empty feedback accepted")
	}
	if err := SendBack(context.Background(), f.deps, f.proj.ID, "T-1", "Handle the empty case too"); err != nil {
		t.Fatal(err)
	}
	it := f.item(t)
	if it.Status != backlog.Ready || noteOf(it, backlog.KeyFeedback) != "Handle the empty case too" ||
		noteOf(it, backlog.KeyBranch) != run.Branch || noteOf(it, backlog.KeyRun) != "" {
		t.Fatalf("item = %v %+v", it.Status, it.Notes)
	}
	if r := f.run(t); r.State != dispatch.StateSentBack {
		t.Fatalf("run state = %s", r.State)
	}
	if !exists(run.Worktree) {
		t.Fatal("worktree removed on send back")
	}
	if err := Merge(context.Background(), f.deps, f.proj.ID, "T-1"); !errors.Is(err, ErrNotInReview) {
		t.Fatalf("merge after send back: %v", err)
	}
}

func TestDiscard(t *testing.T) {
	f := setup(t, agent{"feature.go": "package alpha\n"})
	run := f.run(t)
	if err := Discard(context.Background(), f.deps, f.proj.ID, "T-1", "wrong approach"); err != nil {
		t.Fatal(err)
	}
	it := f.item(t)
	if it.Status != backlog.Blocked || noteOf(it, backlog.KeyBlocked) != "discarded by the owner: wrong approach" ||
		noteOf(it, backlog.KeyBranch) != "" || noteOf(it, backlog.KeyRun) != "" {
		t.Fatalf("item = %v %+v", it.Status, it.Notes)
	}
	if exists(run.Worktree) || git(t, f.proj.Path, "branch", "--list", run.Branch) != "" {
		t.Fatal("worktree or branch left behind")
	}
	var n int
	_ = f.deps.DB.QueryRow(`SELECT COUNT(*) FROM worktrees`).Scan(&n)
	if n != 0 || f.run(t).State != dispatch.StateDiscarded {
		t.Fatalf("worktree rows %d, run %+v", n, f.run(t))
	}
	if err := Discard(context.Background(), f.deps, f.proj.ID, "T-1", "again"); !errors.Is(err, ErrNotInReview) {
		t.Fatalf("second discard: %v", err)
	}
}

func TestGetCapsDiff(t *testing.T) {
	var big strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&big, "line %d\n", i)
	}
	f := setup(t, agent{"big.txt": big.String(), "small.go": "package alpha\n"})
	d, err := Get(context.Background(), f.deps.DB, f.proj.ID, "T-1", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Truncated || len(d.Diff) > 1000 || !strings.Contains(d.Diff, "diff --git") {
		t.Fatalf("diff len %d truncated %v", len(d.Diff), d.Truncated)
	}
	want := map[string]FileStat{"big.txt": {"big.txt", 2000, 0}, "small.go": {"small.go", 1, 0}}
	if len(d.Files) != 2 {
		t.Fatalf("files = %+v", d.Files)
	}
	for _, fs := range d.Files {
		if want[fs.Path] != fs {
			t.Errorf("file %+v, want %+v", fs, want[fs.Path])
		}
	}
	if d.Run.State != dispatch.StateReview {
		t.Fatalf("run = %+v", d.Run)
	}
	full, err := Get(context.Background(), f.deps.DB, f.proj.ID, "T-1", 0)
	if err != nil || full.Truncated || !strings.Contains(full.Diff, "line 1999") {
		t.Fatalf("default cap: truncated %v err %v", full.Truncated, err)
	}
}

// TestFailedMergeKeepsConcurrentBacklogWrite (m1): Merge holds the BACKLOG.md
// lock from saving the bookkeeping files to restoring them, so a backlog
// write that arrives while the merge commit runs waits and survives the
// rollback of a failed commit.
func TestFailedMergeKeepsConcurrentBacklogWrite(t *testing.T) {
	f := setup(t, agent{"feature.go": "package alpha\n"})
	repo := f.proj.Path
	syncDir := t.TempDir()
	started, release := filepath.Join(syncDir, "started"), filepath.Join(syncDir, "release")
	hook := "#!/bin/sh\ntouch '" + started + "'\ni=0\nwhile [ ! -f '" + release + "' ] && [ $i -lt 400 ]; do sleep 0.05; i=$((i+1)); done\nexit 1\n"
	if err := os.WriteFile(filepath.Join(repo, ".git", "hooks", "pre-commit"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	merged := make(chan error, 1)
	go func() { merged <- Merge(context.Background(), f.deps, f.proj.ID, "T-1") }()
	for i := 0; !exists(started); i++ {
		if i > 400 {
			t.Fatal("pre-commit hook never ran")
		}
		time.Sleep(25 * time.Millisecond)
	}
	wrote := make(chan error, 1)
	go func() {
		wrote <- backlog.OpenStore(repo).Update(func(d *backlog.Document) error {
			d.Add(backlog.Item{Kind: 'T', Title: "Captured during the merge", Status: backlog.Ready})
			return nil
		})
	}()
	early := false
	select {
	case err := <-wrote:
		early = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(300 * time.Millisecond):
	}
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := <-merged; !errors.Is(err, ErrCommitFailed) {
		t.Fatalf("merge err = %v", err)
	}
	if !early {
		if err := <-wrote; err != nil {
			t.Fatal(err)
		}
	}
	if early {
		t.Error("a backlog write ran while Merge held the bookkeeping files")
	}
	b, _ := os.ReadFile(filepath.Join(repo, "BACKLOG.md"))
	if !strings.Contains(string(b), "Captured during the merge") {
		t.Fatalf("concurrent write lost by the rollback:\n%s", b)
	}
	if f.item(t).Status != backlog.InReview || f.run(t).State != dispatch.StateReview {
		t.Fatalf("after failed merge: item %v run %s", f.item(t).Status, f.run(t).State)
	}
}

// TestDiscardRemovesEveryRunsWorktree (m5): failed runs keep their worktree
// and branch; discarding the item removes those of all its runs.
func TestDiscardRemovesEveryRunsWorktree(t *testing.T) {
	f := setup(t, agent{"feature.go": "package alpha\n"})
	repo := f.proj.Path
	latest := f.run(t)
	oldWT := filepath.Join(f.deps.Cfg.DataDir, "worktrees", f.proj.ID, "T-1-old")
	git(t, repo, "worktree", "add", "-q", "-b", "baton/T-1-old-attempt", oldWT, "main")
	if _, err := f.deps.DB.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started)
		VALUES ('r-old', ?, 'T-1', 'claude', '', 's', 'baton/T-1-old-attempt', 'main', ?, 'failed', ?)`, f.proj.ID, oldWT, day.Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.deps.DB.Exec(`INSERT INTO worktrees (path, project_id, item_id, run_id) VALUES (?, ?, 'T-1', 'r-old')`, oldWT, f.proj.ID); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "branch", "keep-me") // not baton's: never touched
	if err := Discard(context.Background(), f.deps, f.proj.ID, "T-1", "start over"); err != nil {
		t.Fatal(err)
	}
	for _, wt := range []string{latest.Worktree, oldWT} {
		if exists(wt) {
			t.Errorf("worktree %s left behind", wt)
		}
	}
	if out := git(t, repo, "branch", "--list", "baton/*"); out != "" {
		t.Errorf("branches left behind: %q", out)
	}
	if git(t, repo, "branch", "--list", "keep-me") == "" {
		t.Error("unrelated branch deleted")
	}
	var n int
	_ = f.deps.DB.QueryRow(`SELECT COUNT(*) FROM worktrees`).Scan(&n)
	if n != 0 {
		t.Errorf("worktree rows = %d", n)
	}
}

// TestRemoteRunReview: in the server role the runner's clone is the run's
// worktree path; Merge and Discard work from Baton's repo alone and never
// touch (or run git in) the agent's directory.
func TestRemoteRunReview(t *testing.T) {
	for _, action := range []string{"merge", "discard"} {
		t.Run(action, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "agent")
			f := setupWith(t, agent{"feature.go": "package alpha\n"}, &remoteAgent{t: t, a: agent{"feature.go": "package alpha\n"}, home: home})
			run := f.run(t)
			if run.Worktree != filepath.Join(home, "work", run.ID, "repo") || !exists(filepath.Join(run.Worktree, ".git")) {
				t.Fatalf("worktree %q", run.Worktree)
			}
			var err error
			if action == "merge" {
				err = Merge(context.Background(), f.deps, f.proj.ID, "T-1")
			} else {
				err = Discard(context.Background(), f.deps, f.proj.ID, "T-1", "no")
			}
			if err != nil {
				t.Fatal(err)
			}
			if !exists(filepath.Join(run.Worktree, ".git")) {
				t.Fatal("Baton removed the agent's clone")
			}
			if git(t, f.proj.Path, "branch", "--list", run.Branch) != "" {
				t.Fatal("branch left behind")
			}
			var n int
			_ = f.deps.DB.QueryRow(`SELECT COUNT(*) FROM worktrees`).Scan(&n)
			if n != 0 {
				t.Fatalf("worktree rows = %d", n)
			}
			if action == "merge" && git(t, f.proj.Path, "show", "HEAD:feature.go") != "package alpha" {
				t.Fatal("agent's file not merged")
			}
		})
	}
}

// noGitIdentity removes every identity git could find on its own (global
// config and environment), as on the server, where user baton has none.
func noGitIdentity(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "EMAIL"} {
		t.Setenv(k, "x") // registers the restore
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMergeUsesConfiguredIdentityWithoutRepoIdentity(t *testing.T) {
	f := setup(t, agent{"feature.go": "package alpha"})
	repo := f.proj.Path
	noGitIdentity(t)
	f.deps.Cfg.Git = config.GitCfg{Name: "Baton Default", Email: "baton@example.invalid"}
	if err := Merge(context.Background(), f.deps, f.proj.ID, "T-1"); err != nil {
		t.Fatalf("Merge = %v", err)
	}
	if got := git(t, repo, "log", "-1", "--format=%an|%ae|%cn|%ce"); got != "Baton Default|baton@example.invalid|Baton Default|baton@example.invalid" {
		t.Fatalf("merge commit identity = %q", got)
	}
	if st := f.item(t).Status; st != backlog.Done {
		t.Fatalf("item = %s", st)
	}
	if out, err := exec.Command("git", "-C", repo, "config", "--local", "--get", "user.name").Output(); err == nil {
		t.Fatalf("identity written to the repo config: %q", out)
	}
}

func TestMergeKeepsRepoIdentity(t *testing.T) {
	f := setup(t, agent{"feature.go": "package alpha"})
	repo := f.proj.Path
	noGitIdentity(t)
	git(t, repo, "config", "user.name", "Alex")
	git(t, repo, "config", "user.email", "alex@example.invalid")
	f.deps.Cfg.Git = config.GitCfg{Name: "Baton Default", Email: "baton@example.invalid"}
	if err := Merge(context.Background(), f.deps, f.proj.ID, "T-1"); err != nil {
		t.Fatalf("Merge = %v", err)
	}
	if got := git(t, repo, "log", "-1", "--format=%cn|%ce"); got != "Alex|alex@example.invalid" {
		t.Fatalf("merge commit identity = %q", got)
	}
}

func TestMergeWithoutAnyIdentityChangesNothing(t *testing.T) {
	f := setup(t, agent{"feature.go": "package alpha"})
	repo := f.proj.Path
	noGitIdentity(t)
	head := git(t, repo, "rev-parse", "HEAD")
	before, _ := os.ReadFile(filepath.Join(repo, "BACKLOG.md"))
	err := Merge(context.Background(), f.deps, f.proj.ID, "T-1")
	if !errors.Is(err, gitident.ErrNoIdentity) || !strings.Contains(err.Error(), "[git] name and email") {
		t.Fatalf("err = %v, want ErrNoIdentity naming the config keys", err)
	}
	if errors.Is(err, ErrMergeConflict) || errors.Is(err, ErrMergeFailed) {
		t.Fatalf("a missing identity is reported as a merge problem: %v", err)
	}
	after, _ := os.ReadFile(filepath.Join(repo, "BACKLOG.md"))
	if string(after) != string(before) || git(t, repo, "rev-parse", "HEAD") != head || f.item(t).Status != backlog.InReview || f.run(t).State != dispatch.StateReview {
		t.Fatal("a refused merge changed something")
	}
}

// TestMergeFailureKinds: only conflicting files are a conflict; any other git
// failure is ErrMergeFailed with git's reason. Either way nothing changes.
func TestMergeFailureKinds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		prepare  func(t *testing.T, repo string)
		want     error
		not      error
		contains string
	}{
		{"conflicting file", func(t *testing.T, repo string) {
			if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# alpha by Alex\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git(t, repo, "commit", "-q", "-m", "alex", "README.md")
		}, ErrMergeConflict, ErrMergeFailed, "README.md"},
		{"index locked, no conflict", func(t *testing.T, repo string) {
			if err := os.WriteFile(filepath.Join(repo, ".git", "index.lock"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(filepath.Join(repo, ".git", "index.lock")) })
		}, ErrMergeFailed, ErrMergeConflict, "index.lock|stash failed"}, // git before 2.46 says the latter
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, agent{"README.md": "# alpha by the agent\n"})
			repo := f.proj.Path
			tc.prepare(t, repo)
			head := git(t, repo, "rev-parse", "HEAD")
			before, _ := os.ReadFile(filepath.Join(repo, "BACKLOG.md"))
			err := Merge(context.Background(), f.deps, f.proj.ID, "T-1")
			if !errors.Is(err, tc.want) || errors.Is(err, tc.not) || !slices.ContainsFunc(strings.Split(tc.contains, "|"), func(s string) bool { return strings.Contains(err.Error(), s) }) {
				t.Fatalf("err = %v, want %v containing %q and not %v", err, tc.want, tc.contains, tc.not)
			}
			after, _ := os.ReadFile(filepath.Join(repo, "BACKLOG.md"))
			if string(after) != string(before) || f.item(t).Status != backlog.InReview || f.run(t).State != dispatch.StateReview ||
				git(t, repo, "rev-parse", "HEAD") != head || exists(filepath.Join(repo, ".git", "MERGE_HEAD")) {
				t.Fatal("a failed merge changed something")
			}
		})
	}
}

// T-56: in the server role a merge queues the run branch for deletion on Forgejo (once its base
// holds the merge) and a discard queues every branch of the item (at once); the local and satellite
// roles queue nothing.
func TestMergeAndDiscardQueueRemoteBranchDeletion(t *testing.T) {
	// forgejoHas stands for a push: the clone's remote-tracking ref of the branch (the tip Forgejo has).
	forgejoHas := func(t *testing.T, f fixture, branch string) {
		t.Helper()
		git(t, f.proj.Path, "update-ref", "refs/remotes/forgejo/"+branch, branch)
	}
	queued := func(f fixture) map[string]string {
		rows, err := f.deps.DB.Query(`SELECT branch, kind || ':' || base_branch FROM remote_branch_deletes`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		out := map[string]string{}
		for rows.Next() {
			var b, k string
			if err := rows.Scan(&b, &k); err != nil {
				t.Fatal(err)
			}
			out[b] = k
		}
		return out
	}
	t.Run("merge, server role", func(t *testing.T) {
		f := setup(t, agent{"feature.go": "package alpha\n"})
		run := f.run(t)
		f.deps.Cfg.Role = config.RoleServer
		forgejoHas(t, f, run.Branch)
		if err := Merge(context.Background(), f.deps, f.proj.ID, "T-1"); err != nil {
			t.Fatal(err)
		}
		if got := queued(f); len(got) != 1 || got[run.Branch] != "merged:"+run.BaseBranch {
			t.Fatalf("queued = %v", got)
		}
	})
	t.Run("a branch Forgejo never had queues nothing", func(t *testing.T) {
		f := setup(t, agent{"feature.go": "package alpha\n"})
		f.deps.Cfg.Role = config.RoleServer
		if err := Discard(context.Background(), f.deps, f.proj.ID, "T-1", "no"); err != nil {
			t.Fatal(err)
		}
		if got := queued(f); len(got) != 0 {
			t.Fatalf("queued = %v", got)
		}
	})
	t.Run("discard, server role", func(t *testing.T) {
		f := setup(t, agent{"feature.go": "package alpha\n"})
		run := f.run(t)
		f.deps.Cfg.Role = config.RoleServer
		forgejoHas(t, f, run.Branch)
		if err := Discard(context.Background(), f.deps, f.proj.ID, "T-1", "no"); err != nil {
			t.Fatal(err)
		}
		if got := queued(f); len(got) != 1 || got[run.Branch] != "discarded:" {
			t.Fatalf("queued = %v", got)
		}
	})
	t.Run("merge and discard, local role", func(t *testing.T) {
		f := setup(t, agent{"feature.go": "package alpha\n"})
		if err := Merge(context.Background(), f.deps, f.proj.ID, "T-1"); err != nil {
			t.Fatal(err)
		}
		if got := queued(f); len(got) != 0 {
			t.Fatalf("queued = %v", got)
		}
	})
}

// A local install that never named a vault merges without a "follow-up step failed" warning:
// there is no brain to write to. A vault the owner named that is missing still fails the step.
func TestAppendHistoryWithoutVault(t *testing.T) {
	f := setup(t, agent{"feature.go": "package alpha\n"})
	f.deps.Vault.Root = filepath.Join(t.TempDir(), "no-vault")
	run := dispatch.Run{ID: "r-1", Branch: "baton/T-1", Summary: "done", USD: 0.5}
	if err := appendHistory(f.deps, f.proj, f.item(t), run); err != nil {
		t.Fatalf("appendHistory without a vault: %v", err)
	}
	if _, err := os.Stat(f.deps.Vault.Root); err == nil {
		t.Error("the missing vault was created")
	}
	f.deps.Cfg.VaultPathSet = true
	if err := appendHistory(f.deps, f.proj, f.item(t), run); err == nil {
		t.Error("a vault named in config.toml that is missing must still be reported")
	}
	f.deps.Cfg.VaultPathSet = false
	f.deps.Cfg.Role = "server"
	if err := appendHistory(f.deps, f.proj, f.item(t), run); err == nil {
		t.Error("a missing vault in the server role must still be reported")
	}
}

// A merge can finish between SendBack's look and its move (a review on Forgejo sends back without a click).
func TestSendBackLeavesAnItemThatBecameDone(t *testing.T) {
	f := setup(t, agent{"feature.go": "package alpha\n"})
	held, moved := make(chan struct{}), make(chan error, 1)
	go func() {
		moved <- backlog.OpenStore(f.proj.Path).Update(func(doc *backlog.Document) error {
			close(held)
			time.Sleep(500 * time.Millisecond) // SendBack reads "In review" and waits for this lock
			return doc.Move("T-1", backlog.Done)
		})
	}()
	<-held
	err := SendBack(context.Background(), f.deps, f.proj.ID, "T-1", "late review")
	if merr := <-moved; merr != nil {
		t.Fatal(merr)
	}
	if !errors.Is(err, ErrNotInReview) || f.item(t).Status != backlog.Done {
		t.Fatalf("err = %v, item is %v", err, f.item(t).Status)
	}
}
