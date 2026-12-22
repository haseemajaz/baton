package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/backlog"
)

// T-69 final review, major 1: a merge by hand lands only the commit the gate passed on.

// A commit on the branch after the gate is never merged by hand.
func TestManualMergeIsPinnedToTheGatedCommit(t *testing.T) {
	f := setup(t, agent{"feature.go": "package a\n"})
	run := f.run(t)
	if run.GatedSHA == "" {
		t.Fatal("no gated commit recorded")
	}
	if err := os.WriteFile(filepath.Join(run.Worktree, "late.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, run.Worktree, "add", "-A")
	git(t, run.Worktree, "commit", "-q", "-m", "after the gate")
	err := Merge(context.Background(), f.deps, f.proj.ID, "T-1")
	if !errors.Is(err, ErrBranchMoved) {
		t.Fatalf("merge after a late commit: %v", err)
	}
	if f.item(t).Status != backlog.InReview || git(t, f.proj.Path, "log", "-1", "--format=%s") != "init" {
		t.Fatal("something was merged")
	}
	// A caller's own judged commit must be the gated one too.
	d := f.deps
	d.ExpectTip = git(t, run.Worktree, "rev-parse", "HEAD")
	if err := Merge(context.Background(), d, f.proj.ID, "T-1"); !errors.Is(err, ErrBranchMoved) {
		t.Fatalf("merge expecting the late commit: %v", err)
	}
}

// A run gated before T-69 has no gated commit: a merge needs the owner's confirmation naming the commit.
func TestUngatedRunNeedsAConfirmedCommit(t *testing.T) {
	f := setup(t, agent{"feature.go": "package a\n"})
	run := f.run(t)
	if _, err := f.deps.DB.Exec(`UPDATE runs SET gated_sha = '' WHERE id = ?`, run.ID); err != nil {
		t.Fatal(err)
	}
	tip := git(t, f.proj.Path, "rev-parse", "refs/heads/"+run.Branch)
	err := Merge(context.Background(), f.deps, f.proj.ID, "T-1")
	if !errors.Is(err, ErrUngated) || !strings.Contains(err.Error(), "gated before T-69") || !strings.Contains(err.Error(), tip[:10]) {
		t.Fatalf("ungated merge: %v", err)
	}
	d := f.deps
	d.Ungated = strings.Repeat("0", 40) // another commit than the tip
	if err := Merge(context.Background(), d, f.proj.ID, "T-1"); !errors.Is(err, ErrBranchMoved) {
		t.Fatalf("confirmation for another commit: %v", err)
	}
	d.Ungated = tip
	if err := Merge(context.Background(), d, f.proj.ID, "T-1"); err != nil {
		t.Fatalf("confirmed ungated merge: %v", err)
	}
	if f.item(t).Status != backlog.Done {
		t.Fatalf("item = %s", f.item(t).Status.Title())
	}
	var detail string
	_ = f.deps.DB.QueryRow(`SELECT text FROM events WHERE kind = 'merged' ORDER BY id DESC LIMIT 1`).Scan(&detail)
	if !strings.Contains(detail, "ungated") {
		t.Fatalf("merged event = %q", detail)
	}
}
