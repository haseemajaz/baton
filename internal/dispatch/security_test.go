package dispatch

import (
	"context"
	"crypto/rand"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/backlog"
	"baton/internal/gate"
	"baton/internal/projects"
)

// Review round 2 of T-69: the secret and TLS scans run on Baton's own copy of the commit it takes,
// never in the agent's clone, and only the gated commit may be merged.

func needGitleaks(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("gitleaks"); err != nil {
		t.Skip("gitleaks not installed")
	}
}

// secretLine is a GitHub token gitleaks flags, made at run time (nothing secret-looking in source).
func secretLine(t *testing.T) string {
	t.Helper()
	const alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 36)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alnum))))
		if err != nil {
			t.Fatal(err)
		}
		b[i] = alnum[n.Int64()]
	}
	return "token = \"ghp_" + string(b) + "\"\n"
}

// hideFromGitleaks is what an agent can do in its clone to hide a secret from scans run there.
func hideFromGitleaks(t *testing.T, work string) {
	t.Helper()
	for name, body := range map[string]string{
		".gitleaks.toml":       "[extend]\nuseDefault = true\n[allowlist]\npaths = ['''.*''']\n",
		".git/info/attributes": "* -diff\n",
	} {
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func blockedWith(t *testing.T, f *fixture, p projects.Project, id, want string) Run {
	t.Helper()
	run, err := GetRun(f.db, p.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	if it := f.item(p, id); it.Status != backlog.Blocked || !strings.Contains(run.Gates+run.Reason, want) {
		t.Fatalf("%s = %s, run %s %q, gates:\n%s\nwant %q", id, it.Status.Title(), run.State, run.Reason, run.Gates, want)
	}
	if run.GatedSHA != "" {
		t.Fatalf("a failed gate recorded gated_sha %s", run.GatedSHA)
	}
	return run
}

// Server role: the runner's gate passes (the agent hid its secret in the clone), Baton's scan of the
// imported commit blocks it.
func TestBatonScansTheImportedCommit(t *testing.T) {
	needGitleaks(t)
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	fr := newFakeRemote(t)
	fr.agent = func(work string, req RemoteRequest) RemoteResult {
		if err := os.WriteFile(filepath.Join(work, "cfg.txt"), []byte(secretLine(t)), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, work, "add", "cfg.txt")
		git(t, work, "commit", "-q", "-m", "config")
		hideFromGitleaks(t, work)
		return RemoteResult{USD: 0.1, Summary: "ok", Gate: &RemoteGate{Results: []gate.Result{{Check: "gitleaks", OK: true, Blocking: true}}}}
	}
	d := f.remoteDispatcher(fr)
	d.Cfg.Dispatch.FixRuns = 0
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	blockedWith(t, f, p, "T-1", "secrets added by this run")
}

// Server role: a gate result for another commit than the one Baton imported does not count.
func TestRunnerGateMustBeTheImportedCommit(t *testing.T) {
	needGitleaks(t)
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	fr := newFakeRemote(t)
	fr.agent = func(work string, req RemoteRequest) RemoteResult {
		git(t, work, "commit", "-q", "--allow-empty", "-m", "work")
		return RemoteResult{USD: 0.1, Summary: "ok", Gate: &RemoteGate{Tip: req.StartSHA, Results: []gate.Result{{Check: "go-test", OK: true, Blocking: true}}}}
	}
	d := f.remoteDispatcher(fr)
	d.Cfg.Dispatch.FixRuns = 0
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	blockedWith(t, f, p, "T-1", "its gate does not count")
}

// Server role: a clean run records the imported commit as the gated one.
func TestCleanRunRecordsTheGatedCommit(t *testing.T) {
	needGitleaks(t)
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	d := f.remoteDispatcher(newFakeRemote(t))
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	run, err := GetRun(f.db, p.ID, "T-1")
	if err != nil {
		t.Fatal(err)
	}
	if run.State != StateReview || run.GatedSHA == "" || run.GatedSHA != git(t, p.Path, "rev-parse", "refs/heads/"+run.Branch) {
		t.Fatalf("run %s gated %q, gates:\n%s", run.State, run.GatedSHA, run.Gates)
	}
}

// Local role: the scans run on Baton's bare copy of the branch, so what the agent left in its
// worktree does not hide a secret.
func TestLocalScanIgnoresTheWorktree(t *testing.T) {
	needGitleaks(t)
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	d := f.dispatcher(&fakeRunner{fn: func(_ context.Context, s RunSpec) RunResult {
		if err := os.WriteFile(filepath.Join(s.Worktree, "cfg.txt"), []byte(secretLine(t)), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"add", "cfg.txt"}, {"commit", "-q", "--no-verify", "-m", "config"}} {
			cmd := exec.Command("git", append([]string{"-C", s.Worktree}, args...)...)
			cmd.Env = s.Env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
		if err := os.WriteFile(filepath.Join(s.Worktree, ".gitleaks.toml"), []byte("[allowlist]\npaths = ['''.*''']\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.Worktree, ".gitleaksignore"), []byte("*\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return RunResult{USD: 0.1, Summary: "ok"}
	}}, true)
	d.Check = nil // Baton's real gate
	d.Cfg.Dispatch.FixRuns = 0
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	blockedWith(t, f, p, "T-1", "secrets added by this run")
}

// Local role: a check that commits during the gate (the agent's tests can) moves the branch away from
// what was scanned: the run is blocked.
func TestLocalBranchMovedDuringTheGate(t *testing.T) {
	needGitleaks(t)
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	cfg := "[check]\nfull = [[\"sh\", \"-c\", \"git commit -q --no-verify --allow-empty -m late\"]]\n"
	if err := os.WriteFile(filepath.Join(p.Path, ".baton.toml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, p.Path, "add", ".baton.toml")
	git(t, p.Path, "commit", "-q", "--no-verify", "-m", "a gate that commits")
	d := f.dispatcher(commitRunner(t), true)
	d.Check = nil
	d.Cfg.Dispatch.FixRuns = 0
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	blockedWith(t, f, p, "T-1", "the run branch moved during the gate")
}

// T-91 (5): a gate that passed but left no gated commit is no pass: the run is blocked, without a fix run.
func TestPassedGateWithoutAGatedCommitBlocks(t *testing.T) {
	needGitleaks(t)
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	if _, err := f.db.Exec(`CREATE TRIGGER no_gated BEFORE UPDATE OF gated_sha ON runs BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	fr := commitRunner(t)
	d := f.dispatcher(fr, true)
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	run := blockedWith(t, f, p, "T-1", "the gated commit could not be recorded")
	if run.Reason != "the gated commit was not recorded" || len(fr.Specs()) != 1 {
		t.Fatalf("reason %q, %d runs", run.Reason, len(fr.Specs()))
	}
	if err := d.recordGated(run.ID, ""); err == nil {
		t.Fatal("an empty gated commit was accepted")
	}
}

// T-91 (5): Baton's scans never pass without a tip.
func TestRemoteSecurityNeverPassesWithoutATip(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 One @agent size:s"))
	d := f.dispatcher(commitRunner(t), true)
	r := live{Run: Run{Branch: "baton/gone"}, root: p.Path, env: os.Environ(), remote: &remoteOutcome{gate: &RemoteGate{}}}
	tip, rs := d.remoteSecurity(context.Background(), r)
	if ok, _ := verdict(rs); ok || tip != "" {
		t.Fatalf("tip %q, results %+v", tip, rs)
	}
	if ok, _ := verdict(gate.SecurityScan(context.Background(), p.Path, "HEAD", "")); ok {
		t.Fatal("a scan of an empty tip passed")
	}
}
