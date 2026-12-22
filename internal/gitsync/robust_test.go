package gitsync

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/events"
	"baton/internal/projects"
)

func (e *env) eventText(kind string) string {
	e.t.Helper()
	evs, err := events.List(e.db, time.Time{}, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if ev.Kind == kind {
			out = append(out, ev.Text)
		}
	}
	return strings.Join(out, "\n")
}

// interruptRebase leaves the server's main tree in the middle of a rebase
// onto forgejo/main: rebase-merge dir, detached HEAD. byBaton adds Baton's
// operation marker (a Baton rebase killed halfway); without it the rebase
// is someone's by hand.
func (e *env) interruptRebase(byBaton bool) {
	e.t.Helper()
	if byBaton {
		if _, err := MarkOperation(e.ctx, e.p.Path, "rebase"); err != nil {
			e.t.Fatal(err)
		}
	}
	git(e.t, e.p.Path, "fetch", "-q", Remote)
	cmd := exec.Command("git", "-C", e.p.Path, "-c", "core.editor=true", "rebase", "-q", "--exec", "false", "refs/remotes/forgejo/main")
	if out, err := cmd.CombinedOutput(); err == nil {
		e.t.Fatalf("rebase did not stop: %s", out)
	}
	if !e.s.rebasing(e.ctx, e.p.Path) {
		e.t.Fatal("no rebase in progress")
	}
}

func TestRunGitLocalCommandsSurviveCancel(t *testing.T) {
	e := newEnv(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// A cancelled serve must not kill a local, mutating git command halfway.
	writeFile(t, e.p.Path, "BACKLOG.md", seedBacklog+"\n")
	if _, err := RunGit(ctx, e.p.Path, "commit", "-q", "-am", "local"); err != nil {
		t.Fatalf("local commit with a cancelled context: %v", err)
	}
	// Network commands stop with the context.
	if _, err := RunGit(ctx, e.p.Path, "fetch", "-q", Remote); err == nil {
		t.Fatal("fetch ran with a cancelled context")
	}
}

func TestGitEnvSSH(t *testing.T) {
	env := gitEnv()
	want := "GIT_SSH_COMMAND=" + SSHCommand
	if !slices.Contains(env, want) || !slices.Contains(env, "GIT_TERMINAL_PROMPT=0") {
		t.Fatalf("git env lacks %q", want)
	}
	for _, o := range []string{"BatchMode=yes", "StrictHostKeyChecking=yes", "ConnectTimeout=10", "ServerAliveInterval=15", "ServerAliveCountMax=4"} {
		if !strings.Contains(SSHCommand, o) {
			t.Errorf("SSHCommand lacks %s", o)
		}
	}
}

func TestSyncAbortsInterruptedRebase(t *testing.T) {
	e := newEnv(t, nil)
	e.serverMove("T-1", backlog.Done)
	git(t, e.p.Path, "commit", "-q", "-am", "backlog: T-1 -> Done")
	local := git(t, e.p.Path, "rev-parse", "HEAD")
	mac := e.macPush("code from the mac", map[string]string{"code.go": "package alpha\n"})
	e.interruptRebase(true)

	// The bookkeeper must not commit on the detached HEAD meanwhile.
	e.serverMove("T-2", backlog.Blocked)
	b := &Bookkeeper{Syncer: e.s}
	if err := b.Flush(e.ctx, e.p); err == nil || !strings.Contains(err.Error(), "base branch") {
		t.Fatalf("Flush during a rebase = %v, want a refusal", err)
	}
	if n := git(t, e.p.Path, "rev-list", "--count", "HEAD", "^"+mac); n != "1" {
		t.Fatalf("bookkeeper committed on the detached HEAD (%s commits over the mac's)", n)
	}
	git(t, e.p.Path, "checkout", "-q", "--", "BACKLOG.md")

	st, err := e.s.Sync(e.ctx, e.p)
	if err != nil {
		t.Fatalf("Sync after an interrupted rebase: %+v %v", st, err)
	}
	if e.s.rebasing(e.ctx, e.p.Path) {
		t.Fatal("rebase still in progress")
	}
	if br := git(t, e.p.Path, "symbolic-ref", "--short", "HEAD"); br != "main" {
		t.Fatalf("HEAD = %s", br)
	}
	git(t, e.bare, "merge-base", "--is-ancestor", mac, "main")
	if !strings.Contains(e.remoteFile("BACKLOG.md"), "- [x] T-1 First") {
		t.Fatalf("the bookkeeping commit %s was lost", short(local))
	}
	if msg := e.eventText("sync_recovered"); !strings.Contains(msg, "rebase") {
		t.Fatalf("no sync_recovered event for the aborted rebase: %q", msg)
	}
}

// TestSyncLeavesForeignRebase: a rebase the owner runs by hand in the
// server's main tree (no Baton marker) is not aborted; the project pauses.
func TestSyncLeavesForeignRebase(t *testing.T) {
	e := newEnv(t, nil)
	e.serverMove("T-1", backlog.Done)
	git(t, e.p.Path, "commit", "-q", "-am", "backlog: T-1 -> Done")
	e.macPush("code from the mac", map[string]string{"code.go": "package alpha\n"})
	e.interruptRebase(false)
	st, err := e.s.Sync(e.ctx, e.p)
	if !errors.Is(err, ErrPaused) || !strings.Contains(st.Reason, "rebase") {
		t.Fatalf("Sync = %+v %v, want paused for the rebase in progress", st, err)
	}
	if !e.s.rebasing(e.ctx, e.p.Path) {
		t.Fatal("The owner's rebase was aborted")
	}
}

func TestSyncRemovesStaleBacklogTemp(t *testing.T) {
	e := newEnv(t, nil)
	writeFile(t, e.p.Path, ".BACKLOG.md.tmp-123456", "half written\n")
	writeFile(t, e.p.Path, "docs/.backlog-archive.md.tmp-99", "half written\n")
	keep := filepath.Join(e.p.Path, ".BACKLOG.md.tmp-dir")
	if err := os.Mkdir(keep, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, keep, "x", "not ours\n")
	e.macPush("mac change", map[string]string{"code.go": "package alpha\n"})
	if _, err := e.s.Sync(e.ctx, e.p); err != nil && !strings.Contains(err.Error(), ".BACKLOG.md.tmp-dir") {
		t.Fatalf("Sync = %v", err)
	}
	for _, f := range []string{".BACKLOG.md.tmp-123456", "docs/.backlog-archive.md.tmp-99"} {
		if _, err := os.Stat(filepath.Join(e.p.Path, f)); !os.IsNotExist(err) {
			t.Fatalf("stale %s left: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(keep, "x")); err != nil {
		t.Fatal("a directory matching the pattern was removed")
	}
}

func TestHangingFetchDoesNotBlockBacklogWrite(t *testing.T) {
	entered, unblock := make(chan struct{}), make(chan struct{})
	var once sync.Once
	gitFn := func(ctx context.Context, dir string, args ...string) (string, error) {
		if len(args) > 0 && args[0] == "fetch" {
			once.Do(func() { close(entered) })
			<-unblock
		}
		return RunGit(ctx, dir, args...)
	}
	e := newEnv(t, gitFn)
	done := make(chan error, 1)
	go func() {
		_, err := e.s.Sync(e.ctx, e.p)
		done <- err
	}()
	<-entered
	wrote := make(chan error, 1)
	go func() {
		wrote <- backlog.OpenStore(e.p.Path).Update(func(d *backlog.Document) error { return d.Move("T-1", backlog.Done) })
	}()
	select {
	case err := <-wrote:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(unblock)
		t.Fatal("a backlog write waited for a hanging fetch")
	}
	close(unblock)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSyncPushesOutsideTheLock(t *testing.T) {
	var e *env
	locked := false
	gitFn := func(ctx context.Context, dir string, args ...string) (string, error) {
		if len(args) > 0 && (args[0] == "push" || args[0] == "fetch") {
			// Probe the BACKLOG.md lock from another Store: it must be free.
			got := make(chan struct{})
			go func() {
				_, release, err := backlog.OpenStore(e.p.Path).Hold()
				if err == nil {
					release()
				}
				close(got)
			}()
			select {
			case <-got:
			case <-time.After(3 * time.Second):
				locked = true
			}
		}
		return RunGit(ctx, dir, args...)
	}
	e = newEnv(t, gitFn)
	e.serverMove("T-1", backlog.Done)
	git(t, e.p.Path, "commit", "-q", "-am", "backlog: T-1 -> Done")
	e.macPush("mac change", map[string]string{"code.go": "package alpha\n"})
	if _, err := e.s.Sync(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if locked {
		t.Fatal("a network git command ran under the BACKLOG.md lock")
	}
	if !strings.Contains(e.remoteFile("BACKLOG.md"), "- [x] T-1 First") {
		t.Fatal("not pushed")
	}
}

func TestSyncRecordsDroppedOutsideText(t *testing.T) {
	e := newEnv(t, nil)
	e.serverMove("T-1", backlog.Done)
	git(t, e.p.Path, "commit", "-q", "-am", "backlog: T-1 -> Done")
	macMD := strings.Replace(strings.Replace(seedBacklog, "T-1 First", "T-1 First on mac", 1), "# Backlog\n", "# Backlog\n\nNotes the owner wrote on the Mac.\n", 1)
	e.macPush("hand edit", map[string]string{"BACKLOG.md": macMD})
	if _, err := e.s.Sync(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if msg := e.eventText("backlog_conflict"); !strings.Contains(msg, "outside the items") {
		t.Fatalf("backlog_conflict events = %q, want one about text outside the items", msg)
	}
}

func TestSyncRenumbersSameNewID(t *testing.T) {
	e := newEnv(t, nil)
	if err := backlog.OpenStore(e.p.Path).Update(func(d *backlog.Document) error {
		d.Add(backlog.Item{Title: "Server task", Status: backlog.Ready})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	git(t, e.p.Path, "commit", "-q", "-am", "backlog: T-3 added")
	e.macPush("mac adds", map[string]string{"BACKLOG.md": strings.Replace(seedBacklog, "- [ ] T-2 Second\n", "- [ ] T-2 Second\n- [ ] T-3 Mac task\n", 1)})
	if _, err := e.s.Sync(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	doc, _ := backlog.Parse([]byte(e.remoteFile("BACKLOG.md")))
	t3, t4 := doc.Find("T-3"), doc.Find("T-4")
	if t3 == nil || t3.Title != "Server task" || t4 == nil || t4.Title != "Mac task" || !slices.Contains(t4.Body, "Conflict: renumbered from T-3") {
		t.Fatalf("T-3 = %+v, T-4 = %+v\n%s", t3, t4, e.remoteFile("BACKLOG.md"))
	}
}

func TestPushMissingBranches(t *testing.T) {
	var mu sync.Mutex
	var pushes []string
	gitFn := func(ctx context.Context, dir string, args ...string) (string, error) {
		if len(args) > 0 && args[0] == "push" {
			mu.Lock()
			pushes = append(pushes, strings.Join(args, " "))
			mu.Unlock()
		}
		return RunGit(ctx, dir, args...)
	}
	e := newEnv(t, gitFn)
	git(t, e.p.Path, "branch", "baton/T-1-first")
	git(t, e.p.Path, "branch", "baton/T-2-second")
	if err := e.s.PushBranch(e.ctx, e.p, "baton/T-2-second"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Sync(e.ctx, e.p); err != nil { // fetches the remote-tracking refs
		t.Fatal(err)
	}
	pushes = nil
	if err := e.s.PushMissingBranches(e.ctx, e.p, []string{"baton/T-1-first", "baton/T-2-second", "baton/T-9-gone", "main"}); err != nil {
		t.Fatal(err)
	}
	if got := git(t, e.bare, "branch", "--list", "baton/T-1-first"); !strings.Contains(got, "baton/T-1-first") {
		t.Fatal("missing agent branch not pushed")
	}
	if len(pushes) != 1 || !strings.Contains(pushes[0], "baton/T-1-first") {
		t.Fatalf("pushes = %q, want only the missing branch", pushes)
	}
}

func TestBookkeeperTouchDirty(t *testing.T) {
	e := newEnv(t, nil)
	b := &Bookkeeper{Syncer: e.s, Quiet: time.Hour}
	defer func() { _ = b.Close(e.ctx) }()
	clean := projects.Project{ID: "clean", Path: e.mac, Name: "clean"}
	if err := b.TouchDirty(e.ctx, []projects.Project{e.p, clean}); err != nil {
		t.Fatal(err)
	}
	if b.Pending(e.p.ID) {
		t.Fatal("a clean project was touched")
	}
	e.serverMove("T-1", backlog.Done)
	if err := b.TouchDirty(e.ctx, []projects.Project{e.p, clean}); err != nil {
		t.Fatal(err)
	}
	if !b.Pending(e.p.ID) || b.Pending("clean") {
		t.Fatal("dirty bookkeeping not scheduled for a commit")
	}
}

func TestCloneChecksOutMain(t *testing.T) {
	var cloneArgs []string
	e := newEnv(t, func(ctx context.Context, dir string, args ...string) (string, error) {
		if len(args) > 0 && args[0] == "clone" {
			cloneArgs = args
		}
		return RunGit(ctx, dir, args...)
	})
	_ = e
	if i := slices.Index(cloneArgs, "--branch"); i < 0 || cloneArgs[i+1] != "main" {
		t.Fatalf("clone args = %q, want --branch main", cloneArgs)
	}
}

// interruptRevert leaves the server's main tree in the middle of a revert that stopped on a conflict
// (REVERT_HEAD), as a Baton Revert killed halfway does.
func (e *env) interruptRevert(byBaton bool) string {
	e.t.Helper()
	writeFile(e.t, e.p.Path, "rev.txt", "one\n")
	git(e.t, e.p.Path, "add", "-A")
	git(e.t, e.p.Path, "commit", "-q", "-m", "add rev.txt")
	first := git(e.t, e.p.Path, "rev-parse", "HEAD")
	writeFile(e.t, e.p.Path, "rev.txt", "two\n")
	git(e.t, e.p.Path, "commit", "-q", "-am", "change rev.txt")
	head := git(e.t, e.p.Path, "rev-parse", "HEAD")
	if byBaton {
		if _, err := MarkOperation(e.ctx, e.p.Path, "revert"); err != nil {
			e.t.Fatal(err)
		}
	}
	cmd := exec.Command("git", "-C", e.p.Path, "revert", "--no-commit", first)
	if out, err := cmd.CombinedOutput(); err == nil {
		e.t.Fatalf("revert did not stop: %s", out)
	}
	if !e.s.gitPathExists(e.ctx, e.p.Path, "REVERT_HEAD") {
		e.t.Fatal("no revert in progress")
	}
	return head
}

// m7: a revert Baton started and died in is aborted by the sync loop; the tree is as it was.
func TestSyncAbortsInterruptedRevert(t *testing.T) {
	e := newEnv(t, nil)
	head := e.interruptRevert(true)
	if _, err := e.s.Sync(e.ctx, e.p); err != nil {
		t.Fatalf("Sync after an interrupted revert: %v", err)
	}
	if e.s.gitPathExists(e.ctx, e.p.Path, "REVERT_HEAD") {
		t.Fatal("revert still in progress")
	}
	if git(t, e.p.Path, "rev-parse", "HEAD") != head || git(t, e.p.Path, "status", "--porcelain") != "" {
		t.Fatal("the tree is not as it was before the revert")
	}
	if msg := e.eventText("sync_recovered"); !strings.Contains(msg, "revert") {
		t.Fatalf("no sync_recovered event for the aborted revert: %q", msg)
	}
}

// A revert the owner runs by hand (no Baton marker) is left alone and the project pauses.
func TestSyncLeavesForeignRevert(t *testing.T) {
	e := newEnv(t, nil)
	e.interruptRevert(false)
	st, err := e.s.Sync(e.ctx, e.p)
	if !errors.Is(err, ErrPaused) || !strings.Contains(st.Reason, "revert") {
		t.Fatalf("Sync = %+v %v, want paused for the revert in progress", st, err)
	}
	if !e.s.gitPathExists(e.ctx, e.p.Path, "REVERT_HEAD") {
		t.Fatal("Alex's revert was aborted")
	}
}
