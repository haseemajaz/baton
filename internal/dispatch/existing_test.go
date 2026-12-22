package dispatch

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"baton/internal/backlog"
	"baton/internal/gate"
	"baton/internal/projects"
)

// bypassLine is split so this file does not trip the TLS gate itself.
const bypassLine = "var c = tls.Config{Insecure" + "SkipVerify: true}\n"

// T-69 (audit: ftmo-bot T-3/T-4 blocked on a TLS bypass that was in the repo before them): Baton's own
// gate passes a run over a finding that was already there, and files one held fix task for it; a
// second run does not file it again.
func TestPreExistingFindingFilesOneHeldTask(t *testing.T) {
	if _, err := exec.LookPath("gitleaks"); err != nil {
		t.Skip("gitleaks not installed")
	}
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s", "- [ ] T-2 Two @agent size:s"))
	if err := os.WriteFile(filepath.Join(p.Path, "old.go"), []byte("package x\n\n"+bypassLine), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, p.Path, "add", "-A")
	git(t, p.Path, "commit", "-q", "--no-verify", "-m", "old bypass")
	d := f.dispatcher(commitRunner(t), true)
	d.Check = nil // Baton's real gate
	for _, id := range []string{"T-1", "T-2"} {
		if _, err := d.RunNow(context.Background(), p.ID, id); err != nil {
			t.Fatal(err)
		}
		d.Wait()
		if it := f.item(p, id); it.Status != backlog.InReview {
			run, _ := GetRun(f.db, p.ID, id)
			t.Fatalf("%s = %s, want In review (gates: %s)", id, it.Status.Title(), run.Gates)
		}
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		t.Fatal(err)
	}
	var fixes []*backlog.Item
	for _, it := range doc.Items() {
		if slices.Contains(it.Tags, TagGate) {
			fixes = append(fixes, it)
		}
	}
	if len(fixes) != 1 {
		t.Fatalf("fix tasks = %d, want exactly one", len(fixes))
	}
	fx := fixes[0]
	if !slices.Contains(fx.Tags, backlog.TagHeld) || !slices.Contains(fx.Tags, "security") || !strings.Contains(fx.Title, "TLS") ||
		!strings.Contains(strings.Join(fx.Body, "\n"), "old.go") {
		t.Fatalf("fix task = %+v", fx)
	}
	run, _ := GetRun(f.db, p.ID, "T-2")
	if !strings.Contains(run.Gates, "tls-existing") {
		t.Fatalf("the report names the pre-existing finding: %s", run.Gates)
	}
}

// A new bypass in the run's own commits still blocks the run.
func TestNewFindingStillBlocks(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	r := &fakeRunner{fn: func(_ context.Context, s RunSpec) RunResult {
		if err := os.WriteFile(filepath.Join(s.Worktree, "new.go"), []byte("package x\n\n"+bypassLine), 0o644); err != nil {
			return RunResult{Err: err}
		}
		for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "--no-verify", "-m", "agent work"}} {
			cmd := exec.Command("git", append([]string{"-C", s.Worktree}, args...)...)
			cmd.Env = s.Env
			if _, err := cmd.CombinedOutput(); err != nil {
				return RunResult{Err: err}
			}
		}
		return RunResult{USD: 0.1, Summary: "done"}
	}}
	d := f.dispatcher(r, true)
	d.Check = nil
	d.Cfg.Dispatch.FixRuns = 0
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if it := f.item(p, "T-1"); it.Status != backlog.Blocked {
		t.Fatalf("T-1 = %s, want Blocked", it.Status.Title())
	}
}

// The runner's gate gets the run's base in its inputs (Baton's choice, never the agent's).
func TestRemoteGateGetsTheBase(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	fr := newFakeRemote(t)
	d := f.remoteDispatcher(fr)
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if len(fr.reqs) != 1 || fr.reqs[0].Gate.Base == "" || fr.reqs[0].Gate.Base != fr.reqs[0].StartSHA {
		t.Fatalf("gate base = %q, start = %q", fr.reqs[0].Gate.Base, fr.reqs[0].StartSHA)
	}
}

// A remote result marked pre-existing files the fix task as well.
func TestRemotePreExistingFilesTask(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	fr := newFakeRemote(t)
	fr.agent = func(work string, req RemoteRequest) RemoteResult {
		if err := os.WriteFile(filepath.Join(work, "x.txt"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, work, "add", "-A")
		git(t, work, "commit", "-q", "-m", "agent work")
		return RemoteResult{USD: 0.2, Summary: "ok", Gate: &RemoteGate{Results: []gate.Result{
			{Check: "gitleaks", OK: true, Blocking: true},
			{Check: "gitleaks-existing", OK: false, PreExisting: true, Output: "leaks found: 1 (redacted)"},
		}}}
	}
	d := f.remoteDispatcher(fr)
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if it := f.item(p, "T-1"); it.Status != backlog.InReview {
		t.Fatalf("T-1 = %s", it.Status.Title())
	}
	doc, _ := backlog.OpenStore(p.Path).Load()
	found := false
	for _, it := range doc.Items() {
		if slices.Contains(it.Tags, TagGate) && it.Owner == d.Cfg.Owner() && strings.Contains(it.Title, "Secrets") {
			found = true
		}
	}
	if !found {
		t.Fatal("no held task for the secrets already in the history")
	}
}

// Review M3: a run that continues an item's branch gets the gate configuration of the base commit,
// never the .baton.toml an earlier run's agent committed on that branch.
func TestGateConfigIsTheBases(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	fr := newFakeRemote(t)
	calls := 0
	fr.agent = func(work string, req RemoteRequest) RemoteResult {
		calls++
		if calls == 1 {
			if err := os.WriteFile(filepath.Join(work, ".baton.toml"), []byte("[check]\nfull = [[\"true\"]]\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git(t, work, "add", "-A")
			git(t, work, "commit", "-q", "-m", "a gate of my own")
		}
		return RemoteResult{USD: 0.1, Summary: "ok", Gate: &RemoteGate{Results: []gate.Result{{Check: "go-test", OK: true, Blocking: true}}}}
	}
	d := f.remoteDispatcher(fr)
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if _, err := setItem(f.db, p, "T-1", backlog.Ready, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE runs SET state = ? WHERE item_id = 'T-1'`, StateFailed); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if len(fr.reqs) != 2 {
		t.Fatalf("runs = %d", len(fr.reqs))
	}
	g := fr.reqs[1].Gate
	if g.BaseConfig == nil || *g.BaseConfig != "" || g.Base == "" || g.Base == fr.reqs[1].StartSHA {
		t.Fatalf("second run's gate inputs: base %q start %q config %v", g.Base, fr.reqs[1].StartSHA, g.BaseConfig)
	}
}
