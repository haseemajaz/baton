package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/gitsync"
	"baton/internal/projects"
)

// TestMergeOnANonMainBase: a server project whose base branch is dev (T-49) next to an old master line. The
// run starts from dev, Merge lands on dev and pushes dev, and neither master nor a main branch is touched or
// made on Forgejo.
func TestMergeOnANonMainBase(t *testing.T) {
	f := setupBranch(t, agent{"feature.go": "package alpha\n"}, nil, "dev")
	repo := f.proj.Path
	run := f.run(t)
	if run.BaseBranch != "dev" {
		t.Fatalf("run base = %q, want dev", run.BaseBranch)
	}
	// An old line next to the base, in the repo and on Forgejo.
	dir := t.TempDir()
	bare := filepath.Join(dir, "alpha.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, bare, "init", "-q", "--bare", "-b", "dev")
	git(t, repo, "remote", "add", gitsync.Remote, bare)
	git(t, repo, "push", "-q", gitsync.Remote, "dev")
	git(t, repo, "branch", "master", "dev")
	git(t, repo, "push", "-q", gitsync.Remote, "master")
	masterBefore := git(t, bare, "rev-parse", "master")

	if _, err := f.deps.DB.Exec(`INSERT INTO project_home (project_id, home, forgejo_repo, base_branch) VALUES (?, 'server', 'labs/labs', 'dev')`, f.proj.ID); err != nil {
		t.Fatal(err)
	}
	s := &gitsync.Syncer{DB: f.deps.DB, Cfg: f.deps.Cfg}
	var pushed []string
	d := f.deps
	d.Sync = func(ctx context.Context, p projects.Project) error { _, err := s.Sync(ctx, p); return err }
	d.Push = func(ctx context.Context, p projects.Project, branch string) error {
		pushed = append(pushed, branch)
		return s.PushMain(ctx, p)
	}
	if err := Merge(context.Background(), d, f.proj.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	if len(pushed) != 1 || pushed[0] != "dev" {
		t.Fatalf("pushed %v, want [dev]", pushed)
	}
	if got, want := git(t, bare, "rev-parse", "dev"), git(t, repo, "rev-parse", "dev"); got != want {
		t.Fatalf("forgejo dev %s, local dev %s", got, want)
	}
	if git(t, bare, "show", "dev:feature.go") != "package alpha" {
		t.Fatal("the merge is not on dev upstream")
	}
	if git(t, bare, "rev-parse", "master") != masterBefore {
		t.Fatal("master moved")
	}
	if strings.Contains(git(t, bare, "branch", "--list"), "main") {
		t.Fatal("a main branch was made upstream")
	}
	if r := f.run(t); r.State != dispatch.StateMerged {
		t.Fatalf("run state = %s", r.State)
	}
	// The main tree stays on the base.
	if head := git(t, repo, "symbolic-ref", "--short", "HEAD"); head != "dev" {
		t.Fatalf("main tree on %q", head)
	}
}

// A base branch that vanished from Forgejo never turns a Merge into "Done, push later": the preflight refuses
// before anything is merged, and a push that finds the branch gone after the merge undoes it. Either way the
// item stays In review with the reason and the local branch is exactly as it was.
func TestMergeRefusedWhenTheBaseIsGoneFromForgejo(t *testing.T) {
	setupGone := func(t *testing.T) (fixture, *gitsync.Syncer, string) {
		f := setupBranch(t, agent{"feature.go": "package alpha\n"}, nil, "dev")
		repo := f.proj.Path
		dir := t.TempDir()
		bare := filepath.Join(dir, "alpha.git")
		if err := os.MkdirAll(bare, 0o755); err != nil {
			t.Fatal(err)
		}
		git(t, bare, "init", "-q", "--bare", "-b", "dev")
		git(t, repo, "remote", "add", gitsync.Remote, bare)
		git(t, repo, "branch", "master", "dev")
		git(t, repo, "push", "-q", gitsync.Remote, "master") // Forgejo keeps master only: dev was deleted
		if _, err := f.deps.DB.Exec(`INSERT INTO project_home (project_id, home, forgejo_repo, base_branch) VALUES (?, 'server', 'labs/labs', 'dev')`, f.proj.ID); err != nil {
			t.Fatal(err)
		}
		return f, &gitsync.Syncer{DB: f.deps.DB, Cfg: f.deps.Cfg}, bare
	}
	unchanged := func(t *testing.T, f fixture, head, bare string) {
		t.Helper()
		if got := git(t, f.proj.Path, "rev-parse", "HEAD"); got != head {
			t.Fatalf("HEAD moved to %s (was %s): a merge commit was left behind", got, head)
		}
		if f.item(t).Status != backlog.InReview || f.run(t).State != dispatch.StateReview {
			t.Fatalf("item %v, run %v: want In review", f.item(t).Status, f.run(t).State)
		}
		if strings.Contains(git(t, bare, "branch", "--list"), "dev") {
			t.Fatal("dev was recreated on Forgejo")
		}
	}
	t.Run("the preflight refuses before the merge", func(t *testing.T) {
		f, s, bare := setupGone(t)
		head := git(t, f.proj.Path, "rev-parse", "HEAD")
		d := f.deps
		d.Preflight = s.CheckBaseUpstream
		d.Push = func(context.Context, projects.Project, string) error { t.Error("pushed"); return nil }
		err := Merge(context.Background(), d, f.proj.ID, "T-1")
		if !errors.Is(err, gitsync.ErrBaseGone) || !strings.Contains(err.Error(), "stays In review") {
			t.Fatalf("Merge = %v, want a refusal for the vanished base", err)
		}
		unchanged(t, f, head, bare)
	})
	t.Run("a push that finds the base gone undoes the merge", func(t *testing.T) {
		f, s, bare := setupGone(t)
		head := git(t, f.proj.Path, "rev-parse", "HEAD")
		d := f.deps
		d.Push = func(ctx context.Context, p projects.Project, _ string) error { return s.PushMain(ctx, p) }
		err := Merge(context.Background(), d, f.proj.ID, "T-1")
		if !errors.Is(err, gitsync.ErrBaseGone) || errors.Is(err, ErrFollowUp) || !strings.Contains(err.Error(), "stays In review") {
			t.Fatalf("Merge = %v, want a refusal, not a follow-up", err)
		}
		unchanged(t, f, head, bare)
		if r := f.run(t); r.State == dispatch.StateMerged {
			t.Fatal("run is Merged")
		}
	})
}
