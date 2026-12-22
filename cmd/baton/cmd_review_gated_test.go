package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/projects"
)

func gitAt(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.invalid"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// T-69 final review, major 1: `baton merge` lands only the commit the gate passed on, and a run
// gated before T-69 merges only with --ungated naming the branch's tip.
func TestCLIMergeIsPinnedToTheGatedCommit(t *testing.T) {
	home := newHome(t)
	runOK(t, "scan")
	runOK(t, "track", "gamma")
	runOK(t, "add", "--project", "gamma", "--owner", "agent", "A task")
	repo := filepath.Join(home, "code/private/gamma")
	gitAt(t, repo, "config", "user.name", "T")
	gitAt(t, repo, "config", "user.email", "t@example.invalid")
	gitAt(t, repo, "add", "-A")
	gitAt(t, repo, "commit", "-q", "--no-verify", "-m", "init")
	base := gitAt(t, repo, "symbolic-ref", "--short", "HEAD")
	gitAt(t, repo, "branch", "baton/T-1-a-task")
	wt := filepath.Join(t.TempDir(), "wt")
	gitAt(t, repo, "worktree", "add", "-q", wt, "baton/T-1-a-task")
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, wt, "add", "-A")
	gitAt(t, wt, "commit", "-q", "--no-verify", "-m", "work")
	gated := gitAt(t, wt, "rev-parse", "HEAD")
	runOK(t, "move", "T-1", "review", "--project", "gamma")
	e, err := openEnv()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, usd, cap_usd, gated_sha)
		VALUES ('r-1', ?, 'T-1', 'claude', 'm', 's', 'baton/T-1-a-task', ?, ?, ?, ?, 0, 3, ?)`,
		projects.ID(repo), base, wt, dispatch.StateReview, time.Now().Unix(), gated); err != nil {
		t.Fatal(err)
	}
	// a commit after the gate
	if err := os.WriteFile(filepath.Join(wt, "late.txt"), []byte("late\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, wt, "add", "-A")
	gitAt(t, wt, "commit", "-q", "--no-verify", "-m", "late")
	late := gitAt(t, wt, "rev-parse", "HEAD")
	merge := func(args ...string) (int, string) {
		var b bytes.Buffer
		code := 0
		msg := captureStderr(t, func() { code = run(append([]string{"merge", "gamma", "T-1"}, args...), &b) })
		return code, msg
	}
	if code, msg := merge(); code != 1 || !strings.Contains(msg, "moved") {
		t.Fatalf("merge after a late commit: %d %s", code, msg)
	}
	// an ungated run: refused without --ungated, merged with it
	if _, err := e.db.Exec(`UPDATE runs SET gated_sha = '' WHERE id = 'r-1'`); err != nil {
		t.Fatal(err)
	}
	e.close()
	if out := runOK(t, "review", "gamma", "T-1"); !strings.Contains(out, "--ungated "+late) {
		t.Fatalf("review: %s", out)
	}
	if code, msg := merge(); code != 1 || !strings.Contains(msg, "gated before T-69") {
		t.Fatalf("unconfirmed ungated merge: %d %s", code, msg)
	}
	if code, msg := merge("--ungated", gated); code != 1 || !strings.Contains(msg, "moved") {
		t.Fatalf("--ungated for an older commit: %d %s", code, msg)
	}
	if code, msg := merge("--ungated", late); code != 0 {
		t.Fatalf("confirmed ungated merge: %d %s", code, msg)
	}
	doc, err := backlog.OpenStore(repo).Load()
	if err != nil {
		t.Fatal(err)
	}
	if it := doc.Find("T-1"); it == nil || it.Status != backlog.Done {
		t.Fatalf("T-1 = %+v", it)
	}
}
