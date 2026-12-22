package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/gitsync"
	"baton/internal/projects"
)

// forgejo gives the fixture's repo a "forgejo" remote (a temp bare repo) and
// a second clone standing in for the owner's Mac.
func (f fixture) forgejo(t *testing.T) (bare, mac string) {
	t.Helper()
	dir := t.TempDir()
	bare = filepath.Join(dir, "alpha.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, bare, "init", "-q", "--bare", "-b", "main")
	git(t, f.proj.Path, "remote", "add", gitsync.Remote, bare)
	git(t, f.proj.Path, "push", "-q", gitsync.Remote, "main")
	mac = filepath.Join(dir, "mac")
	git(t, dir, "clone", "-q", bare, mac)
	return bare, mac
}

// macPush commits a new file on the Mac and pushes main.
func macPush(t *testing.T, mac, name string) string {
	t.Helper()
	git(t, mac, "pull", "-q", "--ff-only")
	if err := os.WriteFile(filepath.Join(mac, name), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, mac, "add", "-A")
	git(t, mac, "commit", "-q", "-m", "mac: "+name)
	git(t, mac, "push", "-q", "origin", "main")
	return git(t, mac, "rev-parse", "HEAD")
}

func isAncestor(t *testing.T, repo, a, b string) bool {
	t.Helper()
	_, err := dispatch.Git(context.Background(), nil, repo, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// TestMergePushRaceKeepsBothSides: The owner pushes to main from the Mac between
// the server's merge commit and its push. No commit may be lost: either the
// re-merge lands both sides on forgejo/main, or the local merge is undone
// and ErrMainMoved reported.
func TestMergePushRaceKeepsBothSides(t *testing.T) {
	for _, races := range []int{1, 2} {
		t.Run(fmt.Sprintf("mac pushes %d times", races), func(t *testing.T) {
			f := setup(t, agent{"feature.go": "package alpha\n"})
			run := f.run(t)
			bare, mac := f.forgejo(t)
			s := &gitsync.Syncer{DB: f.deps.DB, Cfg: f.deps.Cfg}
			var macCommits []string
			pushes := 0
			d := f.deps
			d.Sync = func(ctx context.Context, p projects.Project) error { _, err := s.Sync(ctx, p); return err }
			d.Push = func(ctx context.Context, p projects.Project, branch string) error {
				if branch != "main" {
					t.Errorf("push branch = %q", branch)
				}
				pushes++
				if pushes <= races { // the owner pushes between our merge and our push
					macCommits = append(macCommits, macPush(t, mac, fmt.Sprintf("mac%d.txt", pushes)))
				}
				return s.PushMain(ctx, p)
			}

			err := Merge(context.Background(), d, f.proj.ID, "T-1")
			repo := f.proj.Path
			remote := git(t, bare, "rev-parse", "main")
			for _, c := range macCommits { // nothing the owner pushed is lost
				if !isAncestor(t, bare, c, remote) {
					t.Fatalf("mac commit %s lost from forgejo/main", c)
				}
			}
			if pushes != 2 {
				t.Fatalf("pushes = %d, want 2 (one retry)", pushes)
			}

			if races == 1 {
				if err != nil {
					t.Fatal(err)
				}
				if git(t, repo, "rev-parse", "HEAD") != remote {
					t.Fatal("local main and forgejo/main differ after the re-merge")
				}
				if parents := strings.Fields(git(t, bare, "log", "-1", "--format=%P", "main")); len(parents) != 2 {
					t.Fatalf("forgejo/main is not the merge commit: %v", parents)
				}
				if git(t, bare, "show", "main:feature.go") != "package alpha" || git(t, bare, "show", "main:mac1.txt") != "mac1.txt" {
					t.Fatal("forgejo/main lacks a side")
				}
				if !strings.Contains(git(t, bare, "show", "main:BACKLOG.md"), "- [x] T-1 Add the feature") {
					t.Fatal("pushed BACKLOG.md does not have T-1 Done")
				}
				if r := f.run(t); r.State != dispatch.StateMerged {
					t.Fatalf("run state = %s", r.State)
				}
				if st := git(t, repo, "status", "--porcelain"); st != "" {
					t.Fatalf("tree dirty: %q", st)
				}
				return
			}

			// Main moved twice: merge undone, item In review, branch kept.
			if !errors.Is(err, ErrMainMoved) {
				t.Fatalf("Merge = %v, want ErrMainMoved", err)
			}
			if it := f.item(t); it.Status != backlog.InReview {
				t.Fatalf("item = %v, want In review", it.Status)
			}
			if r := f.run(t); r.State != dispatch.StateReview {
				t.Fatalf("run state = %s", r.State)
			}
			if git(t, repo, "branch", "--list", run.Branch) == "" || !exists(run.Worktree) {
				t.Fatal("run branch or worktree removed")
			}
			if merges := git(t, repo, "rev-list", "--merges", "HEAD"); merges != "" {
				t.Fatalf("local merge not undone: %s", merges)
			}
			if exists(filepath.Join(repo, "feature.go")) {
				t.Fatal("merged file left in the main tree")
			}
			if _, err := dispatch.Git(context.Background(), nil, bare, "show", "main:feature.go"); err == nil {
				t.Fatal("the undone merge reached forgejo")
			}
			if !isAncestor(t, repo, macCommits[0], "HEAD") {
				t.Fatal("local main lost the first mac commit")
			}

			// Merge again: now it lands, with both mac commits.
			d.Push = func(ctx context.Context, p projects.Project, _ string) error { return s.PushMain(ctx, p) }
			if err := Merge(context.Background(), d, f.proj.ID, "T-1"); err != nil {
				t.Fatal(err)
			}
			remote = git(t, bare, "rev-parse", "main")
			for _, c := range macCommits {
				if !isAncestor(t, bare, c, remote) {
					t.Fatalf("mac commit %s lost", c)
				}
			}
			if git(t, bare, "show", "main:feature.go") != "package alpha" || git(t, repo, "rev-parse", "HEAD") != remote {
				t.Fatal("second merge did not land on forgejo")
			}
		})
	}
}

func TestMergePushFailureKeepsLocalMerge(t *testing.T) {
	f := setup(t, agent{"feature.go": "package alpha\n"})
	d := f.deps
	d.Push = func(context.Context, projects.Project, string) error { return errors.New("network down") }
	err := Merge(context.Background(), d, f.proj.ID, "T-1")
	if !errors.Is(err, ErrFollowUp) || !strings.Contains(err.Error(), "network down") {
		t.Fatalf("Merge = %v, want a follow-up push error", err)
	}
	if parents := strings.Fields(git(t, f.proj.Path, "log", "-1", "--format=%P")); len(parents) != 2 {
		t.Fatal("local merge commit not kept")
	}
	if r := f.run(t); r.State != dispatch.StateMerged {
		t.Fatalf("run state = %s", r.State)
	}
}

func TestMergeSyncFailureChangesNothing(t *testing.T) {
	f := setup(t, agent{"feature.go": "package alpha\n"})
	d := f.deps
	d.Sync = func(context.Context, projects.Project) error { return gitsync.ErrPaused }
	d.Push = func(context.Context, projects.Project, string) error {
		t.Fatal("pushed after a failed sync")
		return nil
	}
	head := git(t, f.proj.Path, "rev-parse", "HEAD")
	if err := Merge(context.Background(), d, f.proj.ID, "T-1"); !errors.Is(err, gitsync.ErrPaused) {
		t.Fatalf("Merge = %v", err)
	}
	if git(t, f.proj.Path, "rev-parse", "HEAD") != head || f.item(t).Status != backlog.InReview {
		t.Fatal("a failed sync still merged")
	}
}
