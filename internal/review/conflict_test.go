package review

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestConflicts(t *testing.T) {
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, repo, "add", "-A")
		git(t, repo, "commit", "-q", "-m", name)
	}
	write("a.txt", "one\n")
	git(t, repo, "branch", "clean")
	git(t, repo, "branch", "clash")
	write("a.txt", "main changed it\n")
	git(t, repo, "checkout", "-q", "clean")
	write("b.txt", "new file\n")
	git(t, repo, "checkout", "-q", "clash")
	write("a.txt", "the branch changed it too\n")
	git(t, repo, "checkout", "-q", "main")
	head := git(t, repo, "rev-parse", "HEAD")

	ctx := context.Background()
	if c, err := Conflicts(ctx, repo, "main", "clean"); err != nil || c {
		t.Errorf("clean branch: conflict %v, err %v", c, err)
	}
	if c, err := Conflicts(ctx, repo, "main", "clash"); err != nil || !c {
		t.Errorf("clashing branch: conflict %v, err %v", c, err)
	}
	if _, err := Conflicts(ctx, repo, "main", "nope"); err == nil {
		t.Error("a missing branch is no error")
	}
	if _, err := Conflicts(ctx, repo, "main", "--output=x"); err == nil {
		t.Error("an option-like name was accepted")
	}
	if got := git(t, repo, "rev-parse", "HEAD"); got != head || git(t, repo, "status", "--porcelain") != "" {
		t.Error("the check changed the repository")
	}
}

func TestTips(t *testing.T) {
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "a")
	git(t, repo, "checkout", "-q", "-b", "run")
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "b")
	b, r, err := Tips(context.Background(), repo, "main", "run")
	if err != nil || b != git(t, repo, "rev-parse", "main") || r != git(t, repo, "rev-parse", "run") || b == r {
		t.Fatalf("tips = %q %q %v", b, r, err)
	}
	if _, _, err := Tips(context.Background(), repo, "main", "gone"); err == nil {
		t.Fatal("a missing branch gave tips")
	}
}
