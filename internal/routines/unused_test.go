package routines

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/events"
	"baton/internal/projects"
)

func (f *fixture) commitAt(p projects.Project, subject string, at time.Time) {
	f.t.Helper()
	cmd := exec.Command("git", "-C", p.Path, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", subject)
	cmd.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+at.Format(time.RFC3339), "GIT_AUTHOR_DATE="+at.Format(time.RFC3339))
	if out, err := cmd.CombinedOutput(); err != nil {
		f.t.Fatalf("commit: %v %s", err, out)
	}
}

func (f *fixture) old(name, profile string, days int) projects.Project {
	f.t.Helper()
	p := f.repo(name, profile)
	if _, err := f.db.Exec(`INSERT OR REPLACE INTO project_home (project_id, home) VALUES (?, 'server')`, p.ID); err != nil {
		f.t.Fatal(err)
	}
	git(f.t, p.Path, "checkout", "-q", "--orphan", "aged")
	f.commitAt(p, "work", f.clock.AddDate(0, 0, -days))
	return p
}

func decisions(items []backlog.Item) (out []backlog.Item) {
	for _, it := range items {
		if it.Title == unusedTitle {
			out = append(out, it)
		}
	}
	return out
}

func TestUnusedProjectsAreAskedAboutOnce(t *testing.T) {
	f := newFixture(t)
	rest := f.old("alpha", "private", 100)
	f.commitAt(rest, "backlog: T-1 added", f.clock.AddDate(0, 0, -1)) // Baton's own commit is not work
	busy := f.old("beta", "private", 5)
	work := f.old("tools", "yonder", 300)
	merged := f.old("gamma", "private", 200)
	if _, err := f.db.Exec(`INSERT INTO events (ts, kind, project_id, text) VALUES (?, 'merged', ?, 'T-1')`, f.clock.AddDate(0, 0, -3).Unix(), merged.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SeedUnused(); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SeedUnused(); err != nil { // idempotent
		t.Fatal(err)
	}
	rs, _ := f.svc.List()
	if len(rs) != 1 || !rs[0].Paused || !rs[0].NextRun.IsZero() {
		t.Fatalf("seeded = %+v, want one paused routine", rs)
	}

	out := f.svc.runUnused(t.Context())
	if out.State != RunDone || !strings.Contains(out.Result, "alpha D-") || strings.Contains(out.Result, "tools") {
		t.Fatalf("run = %+v", out)
	}
	ds := decisions(f.items(rest))
	if len(ds) != 1 || ds[0].Status != backlog.NeedsDecision || !strings.Contains(noteText(ds[0], backlog.KeyContext), "100 days ago") {
		t.Fatalf("decision = %+v", ds)
	}
	for _, p := range []projects.Project{busy, work, merged} {
		if n := len(decisions(f.items(p))); n != 0 {
			t.Errorf("%s was asked about", p.Name)
		}
	}
	if out = f.svc.runUnused(t.Context()); out.Filed != "" {
		t.Errorf("asked again: %+v", out)
	}
	if len(f.run.Jobs()) != 0 {
		t.Error("the check started an agent")
	}
}

// The owner's own actions count, through the paths that record them.
func TestUnusedCountsWhatTheOwnerDid(t *testing.T) {
	f := newFixture(t)
	f.svc.Actions.Now = func() time.Time { return *f.clock }
	answered, commented, running, local := f.old("alpha", "private", 100), f.old("beta", "private", 100), f.old("gamma", "private", 100), f.old("delta", "private", 100)
	insertItem(t, answered.Path, "Needs decision", "- [ ] D-1 Which way?")
	insertItem(t, commented.Path, "Ready", "- [ ] T-1 A task size:s")
	if _, err := actions.Decide(f.svc.Actions, answered, "D-1", "left"); err != nil {
		t.Fatal(err)
	}
	if _, err := actions.Comment(f.svc.Actions, commented, "T-1", "alex", "go on"); err != nil {
		t.Fatal(err)
	}
	if err := events.Record(f.db, "run_started", running.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE project_home SET home = 'local' WHERE project_id = ?`, local.ID); err != nil {
		t.Fatal(err)
	}
	if out := f.svc.runUnused(t.Context()); out.State != RunDone || out.Filed != "" {
		t.Errorf("run = %+v, want nothing to ask", out)
	}
}

// A project that cannot be written neither hides what was filed nor takes a later project's place.
func TestUnusedGoesOnAfterAFailure(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores file modes")
	}
	f := newFixture(t)
	broken := f.old("alpha", "private", 300)
	for _, n := range []string{"b1", "b2", "b3"} {
		f.old(n, "private", 100)
	}
	if err := os.Chmod(broken.Path, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(broken.Path, 0o755) })
	out := f.svc.runUnused(t.Context())
	if out.State != RunDone || strings.Count(out.Filed, "\n") != unusedPerRun-1 || !strings.Contains(out.Result, "1 project(s) could not") {
		t.Errorf("run = %+v", out)
	}
}

func TestUnusedAsksAFewAtATimeOldestFirst(t *testing.T) {
	f := newFixture(t)
	for i, n := range []string{"a1", "a2", "a3", "a4"} {
		f.old(n, "private", 100+i*10)
	}
	out := f.svc.runUnused(t.Context())
	if strings.Count(out.Filed, "\n") != unusedPerRun-1 || strings.Contains(out.Filed, "a1") || !strings.Contains(out.Result, "1 more next time") {
		t.Fatalf("run = %+v", out)
	}
}
