package dispatch

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"baton/internal/projects"
)

// TestGitSurvivesCancel: a merge commit or worktree step is not killed
// halfway when serve stops (the context is cancelled); GitTimeout still
// bounds it.
func TestGitSurvivesCancel(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := os.WriteFile(filepath.Join(p.Path, "x.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Git(ctx, nil, p.Path, "add", "x.txt"); err != nil {
		t.Fatalf("add with a cancelled context: %v", err)
	}
	if _, err := Git(ctx, nil, p.Path, "commit", "-q", "-m", "x"); err != nil {
		t.Fatalf("commit with a cancelled context: %v", err)
	}
}
