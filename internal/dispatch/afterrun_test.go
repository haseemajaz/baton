package dispatch

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"baton/internal/gitsync"
	"baton/internal/projects"
)

func TestAgentBranchPushedAfterRun(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent size:s"))
	bare := filepath.Join(f.dir, "forgejo", "alpha.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, bare, "init", "-q", "--bare", "-b", "main")
	git(t, p.Path, "remote", "add", gitsync.Remote, bare)
	git(t, p.Path, "push", "-q", gitsync.Remote, "main")

	s := &gitsync.Syncer{DB: f.db, Cfg: f.cfg}
	d := f.dispatcher(commitRunner(t), true)
	var pushErr error
	var pushed []Run
	d.AfterRun = func(run Run) {
		pushed = append(pushed, run)
		pushErr = s.PushRunBranch(context.Background(), run.ProjectID, run.Branch)
	}
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if pushErr != nil {
		t.Fatal(pushErr)
	}
	if len(pushed) != 1 || pushed[0].State != StateReview || pushed[0].Branch != "baton/T-1-add-the-thing" {
		t.Fatalf("AfterRun got %+v", pushed)
	}
	local := git(t, p.Path, "rev-parse", "refs/heads/"+pushed[0].Branch)
	if remote := git(t, bare, "rev-parse", "refs/heads/"+pushed[0].Branch); remote != local {
		t.Fatalf("forgejo has %s, local branch is %s", remote, local)
	}
}

func TestAfterRunNotCalledOnFailure(t *testing.T) {
	f := newFixture(t)
	f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Add the thing @agent size:s"))
	d := f.dispatcher(commitRunner(t), false) // gates fail
	called := false
	d.AfterRun = func(Run) { called = true }
	if _, err := d.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if called {
		t.Fatal("AfterRun ran for a failed run")
	}
}
