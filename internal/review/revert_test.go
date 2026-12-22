package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/gitsync"
	"baton/internal/projects"
)

// mergedFixture merges T-1 and returns the sha OnMerged reported.
func mergedFixture(t *testing.T, a agent) (fixture, string) {
	t.Helper()
	f := setup(t, a)
	var sha string
	f.deps.OnMerged = func(s string) { sha = s }
	f.deps.Who = "autopilot"
	if err := Merge(context.Background(), f.deps, f.proj.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	if sha == "" || sha != git(t, f.proj.Path, "rev-parse", "HEAD") {
		t.Fatalf("OnMerged sha = %q", sha)
	}
	return f, sha
}

func TestRevertUndoesAMergeAndPutsTheItemBack(t *testing.T) {
	f, sha := mergedFixture(t, agent{"feature.go": "package alpha\n"})
	repo := f.proj.Path
	f.deps.Who = "alex@example.com"
	var pushed []string
	f.deps.Push = func(_ context.Context, _ projects.Project, branch string) error {
		pushed = append(pushed, branch)
		return nil
	}
	if err := Revert(context.Background(), f.deps, f.proj.ID, sha); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(repo, "feature.go")) {
		t.Fatal("the merged file is still there")
	}
	if len(pushed) != 1 || pushed[0] != "main" {
		t.Fatalf("pushed = %v", pushed)
	}
	msg := git(t, repo, "log", "-1", "--format=%B")
	if !strings.HasPrefix(msg, "Revert merge T-1 Add the feature (baton)") || !strings.Contains(msg, "This reverts commit "+sha) ||
		!strings.Contains(msg, "Reverted by alex@example.com") || !strings.Contains(msg, MergeTrailer) {
		t.Fatalf("message = %q", msg)
	}
	// the merge commit carried the item's whole move (Ready to Done), so the revert puts the line
	// back where the repository had it: Ready, to be done again
	if f.item(t).Status != backlog.Ready {
		t.Fatalf("the item is %v after the revert", f.item(t).Status)
	}
	if st := git(t, repo, "status", "--porcelain"); st != "" {
		t.Fatalf("tree dirty after revert: %q", st)
	}
	if r := f.run(t); r.State != "discarded" {
		t.Fatalf("the merged run is %s after the revert, want discarded (the task can run again)", r.State)
	}
	if noteOf(f.item(t), backlog.KeyEvidence) != "" || noteOf(f.item(t), backlog.KeyBranch) != "" {
		t.Fatalf("notes of the undone run are left: %+v", f.item(t).Notes)
	}
	// M4: back as a held task with a note of who reverted it, never plain Ready
	if !slices.Contains(f.item(t).Tags, backlog.TagHeld) || !strings.Contains(noteOf(f.item(t), backlog.KeyFeedback), "Reverted by alex@example.com") {
		t.Fatalf("the item is not held after the revert: %+v", f.item(t))
	}
	var n int
	_ = f.deps.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = 'reverted' AND text LIKE '%by alex@example.com%'`).Scan(&n)
	if n != 1 {
		t.Fatalf("revert events = %d", n)
	}
	// reverting twice is refused
	if err := Revert(context.Background(), f.deps, f.proj.ID, sha); !errors.Is(err, ErrAlreadyReverted) {
		t.Fatalf("second revert: %v", err)
	}
}

func TestRevertRefusals(t *testing.T) {
	f, sha := mergedFixture(t, agent{"feature.go": "package alpha\n"})
	repo := f.proj.Path
	init := git(t, repo, "rev-list", "--max-parents=0", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "later.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "later.txt")
	git(t, repo, "commit", "-q", "-m", "a plain commit")
	plain := git(t, repo, "rev-parse", "HEAD")
	for name, arg := range map[string]string{
		"not a sha":           "--abort",
		"option-looking":      "-1",
		"unknown commit":      strings.Repeat("a", 40),
		"a plain commit":      plain,
		"the first commit":    init,
		"a sha with a suffix": sha + "~1",
	} {
		if err := Revert(context.Background(), f.deps, f.proj.ID, arg); !errors.Is(err, ErrNotRevertable) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// a merge Baton did not make (another subject) is not touched
	git(t, repo, "checkout", "-q", "-b", "side", init)
	if err := os.WriteFile(filepath.Join(repo, "side.txt"), []byte("s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "side.txt")
	git(t, repo, "commit", "-q", "-m", "side")
	git(t, repo, "checkout", "-q", "main")
	git(t, repo, "merge", "-q", "--no-ff", "-m", "Merge side by hand", "side")
	if err := Revert(context.Background(), f.deps, f.proj.ID, git(t, repo, "rev-parse", "HEAD")); !errors.Is(err, ErrNotRevertable) {
		t.Fatalf("a hand merge: %v", err)
	}
	// a dirty tree and another branch
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Revert(context.Background(), f.deps, f.proj.ID, sha); !errors.Is(err, ErrDirtyTree) {
		t.Fatalf("dirty: %v", err)
	}
	git(t, repo, "checkout", "-q", "--", "README.md")
	git(t, repo, "checkout", "-q", "--detach")
	if err := Revert(context.Background(), f.deps, f.proj.ID, sha); !errors.Is(err, ErrWrongBranch) {
		t.Fatalf("detached: %v", err)
	}
}

// A later commit on the same lines makes the revert conflict: it is aborted and nothing changes.
func TestRevertConflictChangesNothing(t *testing.T) {
	f, sha := mergedFixture(t, agent{"README.md": "# alpha by the agent\n"})
	repo := f.proj.Path
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# alpha by the owner later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "commit", "-q", "-am", "later")
	head := git(t, repo, "rev-parse", "HEAD")
	err := Revert(context.Background(), f.deps, f.proj.ID, sha)
	if !errors.Is(err, ErrRevertConflict) || !strings.Contains(err.Error(), "README.md") {
		t.Fatalf("err = %v", err)
	}
	if git(t, repo, "rev-parse", "HEAD") != head || git(t, repo, "status", "--porcelain") != "" || exists(filepath.Join(repo, ".git", "REVERT_HEAD")) {
		t.Fatal("the conflicting revert left something behind")
	}
}

// A push rejected because the branch moved undoes the local revert (never forced).
func TestRevertUndoneWhenThePushIsRejected(t *testing.T) {
	f, sha := mergedFixture(t, agent{"feature.go": "package alpha\n"})
	repo := f.proj.Path
	head := git(t, repo, "rev-parse", "HEAD")
	f.deps.Push = func(context.Context, projects.Project, string) error { return gitsync.ErrMoved }
	err := Revert(context.Background(), f.deps, f.proj.ID, sha)
	if !errors.Is(err, ErrMainMoved) {
		t.Fatalf("err = %v", err)
	}
	if git(t, repo, "rev-parse", "HEAD") != head || !exists(filepath.Join(repo, "feature.go")) || f.item(t).Status != backlog.Done {
		t.Fatal("the rejected revert was not undone")
	}
}

// M5: reverting a merge that is not the newest conflicts on BACKLOG.md (the later merge moved its
// neighbour); Baton's own bookkeeping files take HEAD's version and the revert goes through. M4: the
// older item is back held, the newer one stays Done.
func TestRevertOfAnOlderMergeWithBacklogConflict(t *testing.T) {
	f, sha1 := mergedFixture(t, agent{"one.go": "package alpha\n"})
	repo := f.proj.Path
	// a second task, done after the first
	path := filepath.Join(repo, "BACKLOG.md")
	b, _ := os.ReadFile(path)
	s := strings.Replace(string(b), "## Ready\n\n", "## Ready\n\n- [ ] T-2 Add the second feature @agent size:s\n\n", 1)
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "commit", "-q", "-am", "add T-2")
	d2 := &dispatch.Dispatcher{DB: f.deps.DB, Cfg: f.deps.Cfg, Vault: f.deps.Vault, Runner: func(string) dispatch.Runner { return agent{"two.go": "package alpha\n"} },
		Check: func(context.Context, string) (bool, string) { return true, "ok   go test" }, Now: func() time.Time { return day }}
	if _, err := d2.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	d2.Wait()
	var sha2 string
	f.deps.OnMerged = func(s string) { sha2 = s }
	if err := Merge(context.Background(), f.deps, f.proj.ID, "T-2"); err != nil {
		t.Fatal(err)
	}
	if sha2 == "" || sha2 == sha1 {
		t.Fatalf("second merge sha = %q", sha2)
	}
	if err := Revert(context.Background(), f.deps, f.proj.ID, sha1); err != nil {
		t.Fatalf("reverting the older merge: %v", err)
	}
	if exists(filepath.Join(repo, "one.go")) || !exists(filepath.Join(repo, "two.go")) {
		t.Fatal("the wrong merge was undone")
	}
	doc, err := backlog.OpenStore(repo).Load()
	if err != nil {
		t.Fatal(err)
	}
	one, two := doc.Find("T-1"), doc.Find("T-2")
	if one == nil || two == nil || one.Status != backlog.Ready || !slices.Contains(one.Tags, backlog.TagHeld) || two.Status != backlog.Done {
		t.Fatalf("T-1 %+v, T-2 %+v", one, two)
	}
	if st := git(t, repo, "status", "--porcelain"); st != "" || exists(filepath.Join(repo, ".git", "REVERT_HEAD")) {
		t.Fatalf("left behind: %q", st)
	}
	if strings.Contains(string(mustRead(t, path)), "<<<<<<<") {
		t.Fatal("conflict markers in BACKLOG.md")
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A revert only happens on the project's base branch and while the base can be pushed: either refusal
// changes nothing and leaves the merge in place.
func TestRevertNeedsTheBaseBranchAndPreflight(t *testing.T) {
	f, sha := mergedFixture(t, agent{"feature.go": "package alpha\n"})
	repo := f.proj.Path
	head := git(t, repo, "rev-parse", "HEAD")
	var asked []string
	f.deps.Preflight = func(_ context.Context, _ projects.Project, branch string) error {
		asked = append(asked, branch)
		return errors.New("the base branch is gone from Forgejo")
	}
	f.deps.ProjectBase = func(context.Context, projects.Project) string { return "main" }
	err := Revert(context.Background(), f.deps, f.proj.ID, sha)
	if !errors.Is(err, ErrPreflight) || len(asked) != 1 || asked[0] != "main" {
		t.Fatalf("preflight refusal = %v (asked %v)", err, asked)
	}
	f.deps.Preflight = nil
	f.deps.ProjectBase = func(context.Context, projects.Project) string { return "server-production-state" }
	if err := Revert(context.Background(), f.deps, f.proj.ID, sha); !errors.Is(err, ErrWrongBranch) {
		t.Fatalf("wrong base branch = %v", err)
	}
	f.deps.ProjectBase = func(context.Context, projects.Project) string { return "" }
	if err := Revert(context.Background(), f.deps, f.proj.ID, sha); !errors.Is(err, ErrWrongBranch) {
		t.Fatalf("an unreadable base = %v", err)
	}
	if now := git(t, repo, "rev-parse", "HEAD"); now != head || !exists(filepath.Join(repo, "feature.go")) {
		t.Fatal("a refused revert changed the repository")
	}
	if st := git(t, repo, "status", "--porcelain"); st != "" {
		t.Fatalf("tree dirty after refused reverts: %q", st)
	}
	// the right branch and a passing preflight go through
	f.deps.ProjectBase = func(context.Context, projects.Project) string { return "main" }
	if err := Revert(context.Background(), f.deps, f.proj.ID, sha); err != nil {
		t.Fatal(err)
	}
}
