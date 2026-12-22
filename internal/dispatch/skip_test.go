package dispatch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/projects"
)

// TestSkipAndHold: Skip keeps a project out of dispatch entirely (a
// satellite's server-homed project: neither Tick nor RunNow); Hold keeps
// the dispatcher from starting a project's agents on its own (a freshly
// moved project on the server) while a run the owner asks for still starts.
func TestSkipAndHold(t *testing.T) {
	f := newFixture(t)
	f.cfg.Dispatch.Concurrency = 5
	homed := f.repo("homed", projects.TrackTracked, backlogMD("- [ ] T-1 Agent task @agent size:s"))
	held := f.repo("held", projects.TrackTracked, backlogMD("- [ ] T-1 Agent task @agent size:s", "- [ ] T-2 Second @agent size:s"))
	d := f.dispatcher(&fakeRunner{}, true)
	holding := true
	d.Skip = func(id string) string {
		if id == homed.ID {
			return "homed on the server"
		}
		return ""
	}
	d.Hold = func(id string) bool { return holding && id == held.ID }
	ctx := context.Background()

	started, err := d.Tick(ctx)
	if err != nil || len(started) != 0 {
		t.Fatalf("Tick started %+v %v, want nothing", started, err)
	}
	st, err := d.Status(day)
	if err != nil || len(st.Queue) != 0 {
		t.Fatalf("queue = %+v %v, want empty", st.Queue, err)
	}
	if _, err := d.RunNow(ctx, homed.ID, "T-1"); err == nil || !strings.Contains(err.Error(), "homed on the server") {
		t.Fatalf("RunNow on a skipped project = %v", err)
	}
	if got := f.item(homed, "T-1").Status.Title(); got != "Ready" {
		t.Fatalf("skipped project's item moved to %s", got)
	}
	if _, err := d.RunNow(ctx, held.ID, "T-1"); err != nil {
		t.Fatalf("The owner's run on a held project: %v", err)
	}
	d.Wait()

	holding = false
	started, err = d.Tick(ctx)
	if err != nil || len(started) != 1 || started[0].ProjectID != held.ID {
		t.Fatalf("after release Tick started %+v %v", started, err)
	}
	d.Wait()
}

// TestBeforeStartBranchesFromSyncedMain: BeforeStart (server role: sync
// with Forgejo) runs before the run's branch is cut, so the run starts from
// the up-to-date main.
func TestBeforeStartBranchesFromSyncedMain(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Agent task @agent size:s"))
	d := f.dispatcher(&fakeRunner{}, true)
	calls := 0
	d.BeforeStart = func(_ context.Context, got projects.Project) error {
		calls++
		if got.ID != p.ID {
			t.Errorf("BeforeStart for %s", got.Name)
		}
		// What a sync brings in: a new commit on main.
		if err := os.WriteFile(filepath.Join(p.Path, "synced.txt"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, p.Path, "add", "synced.txt")
		git(t, p.Path, "commit", "-q", "-m", "from forgejo")
		return nil
	}
	r, err := d.RunNow(context.Background(), p.ID, "T-1")
	if err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if calls != 1 {
		t.Fatalf("BeforeStart calls = %d", calls)
	}
	if _, err := os.Stat(filepath.Join(r.Worktree, "synced.txt")); err != nil {
		t.Fatal("the run's branch was cut before the sync")
	}
}
