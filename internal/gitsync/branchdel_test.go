package gitsync

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// agentBranch commits on a baton/ branch in the server's clone and pushes it to Forgejo.
func (e *env) agentBranch(name string) string {
	e.t.Helper()
	git(e.t, e.p.Path, "checkout", "-q", "-b", name, "main")
	writeFile(e.t, e.p.Path, name[len("baton/"):]+".txt", "work\n")
	git(e.t, e.p.Path, "add", "-A")
	git(e.t, e.p.Path, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "agent work on "+name)
	tip := git(e.t, e.p.Path, "rev-parse", "HEAD")
	if err := e.s.PushBranch(e.ctx, e.p, name); err != nil {
		e.t.Fatal(err)
	}
	git(e.t, e.p.Path, "checkout", "-q", "main")
	return tip
}

func (e *env) onForgejo(branch string) bool {
	e.t.Helper()
	return git(e.t, e.bare, "branch", "--list", branch) != ""
}

func (e *env) pending() int { return PendingBranchDeletes(e.db) }

// T-56: a discarded run branch leaves Forgejo at the next round; nothing else does.
func TestDiscardedBranchIsDeletedOnForgejo(t *testing.T) {
	e := newEnv(t, nil)
	tip1 := e.agentBranch("baton/T-1-first")
	e.agentBranch("baton/T-2-second")
	if err := QueueBranchDelete(e.db, e.p.ID, "baton/T-1-first", BranchDiscarded, "", tip1, day); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Sync(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if err := e.s.ProcessBranchDeletes(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if e.onForgejo("baton/T-1-first") || !e.onForgejo("baton/T-2-second") || !e.onForgejo("main") {
		t.Fatalf("branches on Forgejo: %q", git(t, e.bare, "branch", "--list"))
	}
	if e.pending() != 0 {
		t.Fatalf("%d still queued", e.pending())
	}
	if !strings.Contains(strings.Join(e.eventKinds(), " "), "branch_delete") {
		t.Fatalf("no audit event: %v", e.eventKinds())
	}
}

// A merged branch waits until Forgejo's base branch contains it, then goes.
func TestMergedBranchWaitsForTheMergeOnForgejo(t *testing.T) {
	e := newEnv(t, nil)
	tip := e.agentBranch("baton/T-1-first")
	if err := QueueBranchDelete(e.db, e.p.ID, "baton/T-1-first", BranchMerged, "main", tip, day); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Sync(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if err := e.s.ProcessBranchDeletes(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if !e.onForgejo("baton/T-1-first") || e.pending() != 1 {
		t.Fatal("the branch was deleted before its merge reached Forgejo's main (the work would be lost)")
	}
	// merge it locally and push main
	git(t, e.p.Path, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "merge", "-q", "--no-ff", "-m", "Merge T-1", tip)
	git(t, e.p.Path, "push", "-q", Remote, "main")
	if err := e.s.ProcessBranchDeletes(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if e.onForgejo("baton/T-1-first") || e.pending() != 0 {
		t.Fatal("the merged branch is still on Forgejo")
	}
	if got := git(t, e.bare, "log", "--format=%s", "main"); !strings.Contains(got, "agent work on baton/T-1-first") {
		t.Fatalf("the work is not in main: %s", got)
	}
}

func TestBranchDeleteRefusesWhatIsNotAnAgentBranch(t *testing.T) {
	e := newEnv(t, nil)
	for _, b := range []string{"main", "feature/x", "baton/", "baton/a..b", "baton/x y", "baton/x:y", "baton/x^", ""} {
		if err := QueueBranchDelete(e.db, e.p.ID, b, BranchDiscarded, "", "0123456789abcdef", day); err == nil {
			t.Errorf("%q was queued", b)
		}
	}
	if err := QueueBranchDelete(e.db, e.p.ID, "baton/ok", "other", "", "0123456789abcdef", day); err == nil {
		t.Error("unknown kind accepted")
	}
	if err := QueueBranchDelete(e.db, e.p.ID, "baton/ok", BranchMerged, "", "0123456789abcdef", day); err == nil {
		t.Error("a merged branch without a base was accepted")
	}
	if err := QueueBranchDelete(e.db, e.p.ID, "baton/ok", BranchDiscarded, "", "", day); err == nil {
		t.Error("a deletion without the Forgejo tip was accepted")
	}
	// a row someone put in the table by hand is dropped, not pushed
	if _, err := e.db.Exec(`INSERT INTO remote_branch_deletes(project_id, branch, kind, base_branch, tip, created) VALUES(?, 'main', 'discarded', '', 'abcdef0123', ?)`, e.p.ID, day.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := e.s.ProcessBranchDeletes(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if !e.onForgejo("main") || e.pending() != 0 {
		t.Fatalf("main on Forgejo %v, queued %d", e.onForgejo("main"), e.pending())
	}
}

// A failed push is not fatal: it stays queued, is counted and is retried; an absent branch is done.
func TestFailedBranchDeleteIsRetried(t *testing.T) {
	failing := true
	var pushed []string
	e := newEnv(t, func(ctx context.Context, dir string, args ...string) (string, error) {
		if len(args) > 0 && args[0] == "push" && strings.Contains(strings.Join(args, " "), "--delete") {
			pushed = append(pushed, strings.Join(args, " "))
			if failing {
				return "", errors.New("connection refused")
			}
		}
		return RunGit(ctx, dir, args...)
	})
	tip1 := e.agentBranch("baton/T-1-first")
	if err := QueueBranchDelete(e.db, e.p.ID, "baton/T-1-first", BranchDiscarded, "", tip1, day); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Sync(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if err := e.s.ProcessBranchDeletes(e.ctx, e.p); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("err = %v", err)
	}
	var attempts int
	var last string
	if err := e.db.QueryRow(`SELECT attempts, last_error FROM remote_branch_deletes`).Scan(&attempts, &last); err != nil || attempts != 1 || !strings.Contains(last, "connection refused") {
		t.Fatalf("attempts %d last %q %v", attempts, last, err)
	}
	failing = false
	if err := e.s.ProcessBranchDeletes(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if e.onForgejo("baton/T-1-first") || e.pending() != 0 {
		t.Fatal("not deleted on the retry")
	}
	for _, p := range pushed {
		if !strings.Contains(p, "--delete refs/heads/baton/T-1-first") || !strings.Contains(p, "--force-with-lease=refs/heads/baton/T-1-first:"+tip1) ||
			strings.Contains(p, "--force ") || strings.Contains(p, "main") {
			t.Errorf("unexpected push: %s", p)
		}
	}
	// a branch that is already gone from Forgejo just completes
	if err := QueueBranchDelete(e.db, e.p.ID, "baton/T-9-gone", BranchDiscarded, "", "0123456789abcdef", day); err != nil {
		t.Fatal(err)
	}
	if err := e.s.ProcessBranchDeletes(e.ctx, e.p); err != nil || e.pending() != 0 {
		t.Fatalf("gone branch: %v, %d queued", err, e.pending())
	}
}

// The queued tip protects a later run: the discarded run's name is reused, a new run pushes its own commit
// to Forgejo, and the old deletion must not take the new work with it. A live run of the name waits too.
func TestBranchDeleteLeavesALaterRunOfTheSameNameAlone(t *testing.T) {
	e := newEnv(t, nil)
	oldTip := e.agentBranch("baton/T-1-first")
	if err := QueueBranchDelete(e.db, e.p.ID, "baton/T-1-first", BranchDiscarded, "", oldTip, day); err != nil {
		t.Fatal(err)
	}
	// the discard removed the local branch; the next run of the item takes the name again and pushes
	git(t, e.p.Path, "branch", "-q", "-D", "baton/T-1-first")
	git(t, e.p.Path, "checkout", "-q", "-b", "baton/T-1-first", "main")
	writeFile(t, e.p.Path, "second-try.txt", "new work\n")
	git(t, e.p.Path, "add", "-A")
	git(t, e.p.Path, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "second try")
	git(t, e.p.Path, "push", "-q", "--force", Remote, "baton/T-1-first")
	git(t, e.p.Path, "checkout", "-q", "main")
	if _, err := e.s.Sync(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if err := e.s.ProcessBranchDeletes(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if !e.onForgejo("baton/T-1-first") || e.pending() != 0 {
		t.Fatalf("the later run's branch was deleted (on Forgejo %v) or the row stayed (%d)", e.onForgejo("baton/T-1-first"), e.pending())
	}
}

func TestBranchDeleteWaitsWhileARunUsesTheBranch(t *testing.T) {
	e := newEnv(t, nil)
	tip := e.agentBranch("baton/T-1-first")
	if err := QueueBranchDelete(e.db, e.p.ID, "baton/T-1-first", BranchDiscarded, "", tip, day); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, usd, cap_usd, pid)
		VALUES ('r-1', ?, 'T-1', 'claude', 'm', 's', 'baton/T-1-first', 'main', '/nonexistent', 'running', ?, 0, 3, 1)`, e.p.ID, day.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Sync(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if err := e.s.ProcessBranchDeletes(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if !e.onForgejo("baton/T-1-first") || e.pending() != 1 {
		t.Fatal("deleted under a running run")
	}
	if _, err := e.db.Exec(`UPDATE runs SET state = 'failed'`); err != nil {
		t.Fatal(err)
	}
	if err := e.s.ProcessBranchDeletes(e.ctx, e.p); err != nil {
		t.Fatal(err)
	}
	if e.onForgejo("baton/T-1-first") || e.pending() != 0 {
		t.Fatal("not deleted once the run ended")
	}
}
