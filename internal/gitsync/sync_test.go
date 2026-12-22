package gitsync

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/gitident"
	"baton/internal/projects"
	"baton/internal/state"
)

var day = time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

const seedBacklog = "# Backlog\n\n## Ready\n\n- [ ] T-1 First\n- [ ] T-2 Second\n\n## In progress\n\n## In review\n\n## Blocked\n\n## Done\n"

// env is a temp "Forgejo" (bare repo), the server's clone and the owner's Mac clone.
type env struct {
	t    *testing.T
	ctx  context.Context
	db   *state.DB
	s    *Syncer
	p    projects.Project
	bare string
	mac  string
}

func newEnv(t *testing.T, gitFn func(context.Context, string, ...string) (string, error)) *env {
	t.Helper()
	dir := t.TempDir()
	bare := filepath.Join(dir, "forgejo", "alpha.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, bare, "init", "-q", "--bare", "-b", "main")
	seed := filepath.Join(dir, "seed")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "init", "-q", "-b", "main")
	writeFile(t, seed, "BACKLOG.md", seedBacklog)
	writeFile(t, seed, "README.md", "# alpha\n")
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "-q", "-m", "init")
	git(t, seed, "push", "-q", bare, "main")

	db, err := state.Open(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.Server.ReposDir = filepath.Join(dir, "repos")
	s := &Syncer{DB: db, Cfg: cfg, Now: func() time.Time { return day }, Git: gitFn}
	path := s.RepoDir("alpha")
	p := projects.Project{ID: projects.ID(path), Path: path, Name: "alpha", Profile: "private", Git: true, Track: projects.TrackTracked}
	e := &env{t: t, ctx: context.Background(), db: db, s: s, p: p, bare: bare, mac: filepath.Join(dir, "mac")}
	if err := s.Clone(e.ctx, p, bare); err != nil {
		t.Fatal(err)
	}
	if err := s.Clone(e.ctx, p, bare); err != nil { // idempotent
		t.Fatalf("second clone: %v", err)
	}
	if _, err := projects.Sync(db, []projects.Project{p}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO project_home (project_id, home) VALUES (?, 'server')`, p.ID); err != nil {
		t.Fatal(err)
	}
	git(t, filepath.Dir(e.mac), "clone", "-q", bare, e.mac)
	return e
}

func writeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// macPush commits files on the Mac and pushes main to Forgejo.
func (e *env) macPush(msg string, files map[string]string) string {
	e.t.Helper()
	git(e.t, e.mac, "pull", "-q", "--ff-only")
	for name, body := range files {
		writeFile(e.t, e.mac, name, body)
	}
	git(e.t, e.mac, "add", "-A")
	git(e.t, e.mac, "commit", "-q", "-m", msg)
	git(e.t, e.mac, "push", "-q", "origin", "main")
	return git(e.t, e.mac, "rev-parse", "HEAD")
}

// serverMove moves an item in the server's BACKLOG.md (uncommitted).
func (e *env) serverMove(id string, to backlog.Status) {
	e.t.Helper()
	if err := backlog.OpenStore(e.p.Path).Update(func(d *backlog.Document) error { return d.Move(id, to) }); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) remoteFile(name string) string { return git(e.t, e.bare, "show", "main:"+name) }

func (e *env) eventKinds() []string {
	evs, err := events.List(e.db, time.Time{}, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		out = append(out, ev.Kind)
	}
	return out
}

func TestSyncFastForward(t *testing.T) {
	e := newEnv(t, nil)
	sha := e.macPush("code from the mac", map[string]string{"code.go": "package alpha\n"})
	st, err := e.s.Sync(e.ctx, e.p)
	if err != nil {
		t.Fatal(err)
	}
	if st.Ahead != 0 || st.Behind != 0 || st.Paused || !st.At.Equal(day) {
		t.Fatalf("state = %+v", st)
	}
	if head := git(t, e.p.Path, "rev-parse", "HEAD"); head != sha {
		t.Fatalf("server HEAD = %s, want %s", head, sha)
	}
	stored, err := LoadState(e.db, e.p.ID)
	if err != nil || stored.Paused || stored.Reason != "" || !stored.At.Equal(day) {
		t.Fatalf("stored = %+v %v", stored, err)
	}
	// Nothing to do: still fine, nothing pushed.
	if _, err := e.s.Sync(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
}

func TestSyncRebasesBookkeeping(t *testing.T) {
	for _, committed := range []bool{true, false} {
		name := "uncommitted"
		if committed {
			name = "committed"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.serverMove("T-1", backlog.Done)
			if committed {
				git(t, e.p.Path, "commit", "-q", "-am", "backlog: T-1 -> Done")
			}
			mac := e.macPush("code from the mac", map[string]string{"code.go": "package alpha\n"})
			st, err := e.s.Sync(e.ctx, e.p)
			if err != nil {
				t.Fatal(err)
			}
			if st.Ahead != 0 || st.Behind != 0 {
				t.Fatalf("state = %+v", st)
			}
			if merges := git(t, e.bare, "rev-list", "--merges", "main"); merges != "" {
				t.Fatalf("sync created merge commits: %s", merges)
			}
			git(t, e.bare, "merge-base", "--is-ancestor", mac, "main") // fails the test when the mac commit is lost
			if !strings.Contains(e.remoteFile("BACKLOG.md"), "- [x] T-1 First") || e.remoteFile("code.go") != "package alpha" {
				t.Fatalf("forgejo main lacks a side:\n%s", e.remoteFile("BACKLOG.md"))
			}
			if git(t, e.p.Path, "rev-parse", "HEAD") != git(t, e.bare, "rev-parse", "main") {
				t.Fatal("server and forgejo differ")
			}
			if subj := git(t, e.bare, "log", "-1", "--format=%s", "main"); !strings.HasPrefix(subj, "backlog: ") {
				t.Fatalf("top commit = %q, want the rebased bookkeeping commit", subj)
			}
		})
	}
}

func TestSyncBacklogConflictMergedPerItem(t *testing.T) {
	e := newEnv(t, nil)
	e.serverMove("T-1", backlog.Done)
	git(t, e.p.Path, "commit", "-q", "-am", "backlog: T-1 -> Done")
	macMD := strings.NewReplacer("T-1 First", "T-1 First renamed on mac", "T-2 Second", "T-2 Second edited on mac").Replace(seedBacklog)
	e.macPush("hand edit", map[string]string{"BACKLOG.md": macMD})

	if _, err := e.s.Sync(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	got := e.remoteFile("BACKLOG.md")
	doc, problems := backlog.Parse([]byte(got))
	if len(problems) > 0 {
		t.Fatalf("problems %v in\n%s", problems, got)
	}
	t1, t2 := doc.Find("T-1"), doc.Find("T-2")
	if t1 == nil || t1.Status != backlog.Done || t1.Title != "First" {
		t.Fatalf("T-1 = %+v, want the server's version\n%s", t1, got)
	}
	if !slices.Contains(t1.Body, "Conflict: - [ ] T-1 First renamed on mac (Ready)") {
		t.Fatalf("T-1 body = %q", t1.Body)
	}
	if t2 == nil || t2.Title != "Second edited on mac" {
		t.Fatalf("T-2 = %+v, want the mac's edit", t2)
	}
	if !slices.Contains(e.eventKinds(), "backlog_conflict") {
		t.Fatalf("events = %v", e.eventKinds())
	}
	if st := git(t, e.p.Path, "status", "--porcelain"); st != "" {
		t.Fatalf("server tree dirty: %q", st)
	}
}

func TestSyncCodeConflictPauses(t *testing.T) {
	e := newEnv(t, nil)
	writeFile(t, e.p.Path, "README.md", "# alpha on the server\n")
	git(t, e.p.Path, "commit", "-q", "-am", "server code change")
	local := git(t, e.p.Path, "rev-parse", "HEAD")
	e.macPush("mac code change", map[string]string{"README.md": "# alpha on the mac\n"})

	st, err := e.s.Sync(e.ctx, e.p)
	if !errors.Is(err, ErrPaused) || !st.Paused || !strings.Contains(st.Reason, "README.md") {
		t.Fatalf("Sync = %+v %v, want paused", st, err)
	}
	if head := git(t, e.p.Path, "rev-parse", "HEAD"); head != local {
		t.Fatal("paused sync moved local main")
	}
	if e.s.rebasing(e.ctx, e.p.Path) {
		t.Fatal("rebase left in progress")
	}
	stored, err := LoadState(e.db, e.p.ID)
	if err != nil || !stored.Paused || stored.Reason != st.Reason {
		t.Fatalf("stored = %+v %v", stored, err)
	}
	// Still paused on the next tick; the event is recorded once.
	if _, err := e.s.Sync(e.ctx, e.p); !errors.Is(err, ErrPaused) {
		t.Fatalf("second sync = %v", err)
	}
	n := 0
	for _, k := range e.eventKinds() {
		if k == "sync_paused" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("sync_paused events = %d", n)
	}
	if strings.Contains(e.remoteFile("README.md"), "server") {
		t.Fatal("paused sync pushed")
	}

	// The owner integrates by hand on the server; the next sync resumes.
	git(t, e.p.Path, "fetch", "-q", Remote)
	git(t, e.p.Path, "reset", "-q", "--hard", "refs/remotes/forgejo/main")
	if _, err := e.s.Sync(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if stored, _ := LoadState(e.db, e.p.ID); stored.Paused || !slices.Contains(e.eventKinds(), "sync_resumed") {
		t.Fatalf("not resumed: %+v %v", stored, e.eventKinds())
	}
}

func TestSyncDirtyCodePauses(t *testing.T) {
	e := newEnv(t, nil)
	writeFile(t, e.p.Path, "stray.txt", "x\n")
	e.macPush("mac change", map[string]string{"code.go": "package alpha\n"})
	if _, err := e.s.Sync(e.ctx, e.p); !errors.Is(err, ErrPaused) {
		t.Fatalf("Sync = %v, want paused", err)
	}
	if _, err := os.Stat(filepath.Join(e.p.Path, "stray.txt")); err != nil {
		t.Fatal("stray file lost")
	}
}

func TestPushMainRejectedReturnsErrMoved(t *testing.T) {
	e := newEnv(t, nil)
	e.serverMove("T-2", backlog.Blocked)
	git(t, e.p.Path, "commit", "-q", "-am", "backlog: T-2 -> Blocked")
	mac := e.macPush("mac change", map[string]string{"code.go": "package alpha\n"})
	if err := e.s.PushMain(e.ctx, e.p); !errors.Is(err, ErrMoved) {
		t.Fatalf("PushMain = %v, want ErrMoved", err)
	}
	if got := git(t, e.p.Path, "rev-parse", "refs/remotes/forgejo/main"); got != mac {
		t.Fatal("PushMain did not fetch after the rejection")
	}
	if git(t, e.bare, "rev-parse", "main") != mac {
		t.Fatal("forgejo main changed by a rejected push")
	}
}

func TestBookkeeperDebounces(t *testing.T) {
	e := newEnv(t, nil)
	var mu sync.Mutex
	var errs []error
	b := &Bookkeeper{Syncer: e.s, Quiet: 150 * time.Millisecond, OnError: func(_ projects.Project, err error) {
		mu.Lock()
		errs = append(errs, err)
		mu.Unlock()
	}}
	before := git(t, e.bare, "rev-list", "--count", "main")
	for _, mv := range []struct {
		id string
		to backlog.Status
	}{{"T-1", backlog.InProgress}, {"T-1", backlog.Done}, {"T-2", backlog.Blocked}} {
		e.serverMove(mv.id, mv.to)
		b.Touch(e.p)
		time.Sleep(20 * time.Millisecond)
	}
	if !b.Pending(e.p.ID) || git(t, e.bare, "rev-list", "--count", "main") != before {
		t.Fatal("committed before the quiet period")
	}
	deadline := time.Now().Add(10 * time.Second)
	for b.Pending(e.p.ID) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if err := b.Close(e.ctx); err != nil { // waits for the running flush
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	log := git(t, e.bare, "log", "--format=%s", "main")
	if subj := strings.Split(log, "\n"); len(subj) != 2 || subj[0] != "backlog: T-1 -> Done, T-2 -> Blocked" {
		t.Fatalf("forgejo log = %q, want one batched bookkeeping commit", log)
	}
	if st := git(t, e.p.Path, "status", "--porcelain"); st != "" {
		t.Fatalf("tree dirty after flush: %q", st)
	}
	b.Touch(e.p) // closed: ignored
	if b.Pending(e.p.ID) {
		t.Fatal("Touch after Close scheduled a flush")
	}
}

func TestBookkeeperFlushRebasesWhenMoved(t *testing.T) {
	e := newEnv(t, nil)
	b := &Bookkeeper{Syncer: e.s}
	e.serverMove("T-1", backlog.Done)
	b.Touch(e.p)
	e.macPush("mac change", map[string]string{"code.go": "package alpha\n"})
	if err := b.Flush(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if b.Pending(e.p.ID) {
		t.Fatal("Flush left the timer pending")
	}
	if e.remoteFile("code.go") != "package alpha" || !strings.Contains(e.remoteFile("BACKLOG.md"), "- [x] T-1 First") {
		t.Fatal("forgejo main lacks a side")
	}
	if err := b.Flush(e.ctx, e.p); err != nil { // nothing to commit
		t.Fatal(err)
	}
	if err := b.Close(e.ctx); err != nil {
		t.Fatal(err)
	}
}

func TestAgentBranchPushRefusesOthers(t *testing.T) {
	e := newEnv(t, nil)
	for _, br := range []string{"main", "+baton/T-1-x", "feature/x", "baton/T-1:main"} {
		if err := e.s.PushBranch(e.ctx, e.p, br); err == nil {
			t.Fatalf("PushBranch(%q) allowed", br)
		}
	}
}

// pushArgRe is the only push refspec Baton may use: a branch to itself.
var pushArgRe = regexp.MustCompile(`^refs/heads/([A-Za-z0-9._/-]+):refs/heads/([A-Za-z0-9._/-]+)$`)

func TestNeverForcePush(t *testing.T) {
	var mu sync.Mutex
	var calls [][]string
	rec := func(ctx context.Context, dir string, args ...string) (string, error) {
		mu.Lock()
		calls = append(calls, slices.Clone(args))
		mu.Unlock()
		return RunGit(ctx, dir, args...)
	}
	e := newEnv(t, rec)

	// A rebase with a BACKLOG.md conflict, then a push.
	e.serverMove("T-1", backlog.Done)
	git(t, e.p.Path, "commit", "-q", "-am", "backlog: T-1 -> Done")
	e.macPush("hand edit", map[string]string{"BACKLOG.md": strings.Replace(seedBacklog, "T-1 First", "T-1 Renamed", 1)})
	if _, err := e.s.Sync(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	// An agent branch.
	git(t, e.p.Path, "branch", "baton/T-2-second")
	if err := e.s.PushBranch(e.ctx, e.p, "baton/T-2-second"); err != nil {
		t.Fatal(err)
	}
	// A rejected main push, then the bookkeeper's flush that recovers.
	e.serverMove("T-2", backlog.Blocked)
	e.macPush("mac change", map[string]string{"code.go": "package alpha\n"})
	b := &Bookkeeper{Syncer: e.s}
	if err := b.Flush(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	// Forgejo's agent branch moved on: pushing the older local one is
	// rejected, not forced.
	git(t, e.mac, "fetch", "-q", "origin")
	git(t, e.mac, "checkout", "-q", "-b", "other", "origin/baton/T-2-second")
	writeFile(t, e.mac, "other.txt", "x\n")
	git(t, e.mac, "add", "-A")
	git(t, e.mac, "commit", "-q", "-m", "moved on")
	git(t, e.mac, "push", "-q", "origin", "other:refs/heads/baton/T-2-second")
	git(t, e.p.Path, "commit", "-q", "--allow-empty", "-m", "unrelated")
	git(t, e.p.Path, "branch", "-f", "baton/T-2-second", "HEAD")
	if err := e.s.PushBranch(e.ctx, e.p, "baton/T-2-second"); err == nil {
		t.Fatal("diverged agent branch push succeeded: was it forced?")
	}

	mu.Lock()
	defer mu.Unlock()
	pushes := 0
	for _, args := range calls {
		for _, a := range args {
			if strings.Contains(a, "force") || a == "-f" || a == "--mirror" || a == "--delete" || a == "--all" {
				if slices.Contains(args, "push") {
					t.Fatalf("forced push: %q", args)
				}
			}
		}
		if len(args) == 0 || args[0] != "push" {
			continue
		}
		pushes++
		rest := slices.DeleteFunc(slices.Clone(args[1:]), func(a string) bool { return a == "--quiet" })
		if len(rest) != 2 || rest[0] != Remote {
			t.Fatalf("push %q: want exactly the %s remote and one refspec", args, Remote)
		}
		m := pushArgRe.FindStringSubmatch(rest[1])
		if m == nil || m[1] != m[2] {
			t.Fatalf("push refspec %q is not a plain branch-to-itself refspec", rest[1])
		}
	}
	if pushes < 4 {
		t.Fatalf("only %d pushes recorded; the scenario did not exercise pushing", pushes)
	}
}

// noGitIdentity removes every identity git could find on its own, as on the
// server, where user baton has no global git config.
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

// TestBookkeepingCommitsAsConfiguredIdentity: the bookkeeping commit and the
// rebase that replays it (Forgejo moved) use the repo's identity, else [git]
// of the config; with neither, nothing is committed and the error names the keys.
func TestBookkeepingCommitsAsConfiguredIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  config.GitCfg
		repo bool // the server's repo has its own identity
		want string
	}{
		{"configured default", config.GitCfg{Name: "Baton Default", Email: "baton@example.invalid"}, false, "Baton Default|baton@example.invalid"},
		{"repo identity wins", config.GitCfg{Name: "Baton Default", Email: "baton@example.invalid"}, true, "Alex|alex@example.invalid"},
		{"none", config.GitCfg{}, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.s.Cfg.Git = tc.cfg
			if tc.repo {
				git(t, e.p.Path, "config", "user.name", "Alex")
				git(t, e.p.Path, "config", "user.email", "alex@example.invalid")
			}
			b := &Bookkeeper{Syncer: e.s}
			e.serverMove("T-1", backlog.Done)
			b.Touch(e.p)
			e.macPush("mac change", map[string]string{"code.go": "package alpha\n"}) // Forgejo moves: the flush rebases
			noGitIdentity(t)
			err := b.Flush(e.ctx, e.p)
			if tc.want == "" {
				if !errors.Is(err, gitident.ErrNoIdentity) || !strings.Contains(err.Error(), "[git] name and email") {
					t.Fatalf("Flush = %v, want ErrNoIdentity naming the config keys", err)
				}
				if st := git(t, e.p.Path, "status", "--porcelain"); st != "M BACKLOG.md" {
					t.Fatalf("status = %q, want the backlog change left uncommitted", st)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := git(t, e.bare, "log", "-1", "--format=%an|%ae|%cn|%ce", "main"); got != tc.want+"|"+tc.want {
				t.Fatalf("rebased bookkeeping commit identity = %q, want %q twice", got, tc.want)
			}
			if !strings.Contains(e.remoteFile("BACKLOG.md"), "- [x] T-1 First") || e.remoteFile("code.go") != "package alpha" {
				t.Fatal("forgejo main lacks a side")
			}
		})
	}
}

// A panic while the BACKLOG.md lock is held must release it: the flock belongs to the process,
// so a leaked one would block every later write to that backlog until the server restarts.
func TestSyncPanicReleasesTheBacklogLock(t *testing.T) {
	armed := false
	e := newEnv(t, func(ctx context.Context, dir string, args ...string) (string, error) {
		if armed && args[0] != "fetch" { // the fetch is before the lock; the next git call is inside it
			panic("git adapter bug")
		}
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	})
	armed = true
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic did not reach the caller (safego recovers it there)")
			}
		}()
		_, _ = e.s.syncOnce(e.ctx, e.p)
	}()
	armed = false
	done := make(chan error, 1)
	go func() {
		_, release, err := backlog.OpenStore(e.p.Path).Hold()
		if err == nil {
			release()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the BACKLOG.md lock is still held after the panic")
	}
}
