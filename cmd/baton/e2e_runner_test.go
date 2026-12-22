package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/runner"
)

const e2eClaudeToken = "claude-oauth-e2e"

// e2eClaude is the fake claude the runner starts: it records its
// environment in the agent home (its own HOME is the run's,
// <agent home>/work/<run>/home), commits one file and reports a cost.
const e2eClaude = `#!/bin/sh
env > "$HOME/../../../agent-env.txt"
echo "remote work" > remote.txt
git add remote.txt && git commit -q -m "Add the remote thing" || exit 3
echo '{"result":"Added the remote thing.","is_error":false,"total_cost_usd":0.61}'
`

// e2eClaudeScript is the fake claude the runner starts; a test may replace it (and restore it).
var e2eClaudeScript = e2eClaude

// startTestRunner runs `baton runner` in process for the server config sc
// on a short temp socket, accepting this process's uid as Baton's, and
// returns the socket path.
func startTestRunner(t *testing.T, ctx context.Context, sc config.Config, bin string) string {
	t.Helper()
	sockDir, err := os.MkdirTemp("/tmp", "be2e")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(e2eClaudeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sc.Server.AgentHome, 0o750); err != nil {
		t.Fatal(err)
	}
	srv := &runner.Server{Socket: filepath.Join(sockDir, "runner.sock"), BatonUID: os.Getuid(), Home: sc.Server.AgentHome,
		ReposDir: sc.Server.ReposDir, ClaudeBin: filepath.Join(bin, "claude"), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ln, err := srv.Listen()
	if err != nil {
		t.Fatal(err)
	}
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = srv.Serve(rctx, ln); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return srv.Socket
}

// TestE2ERemoteRunner is the server role with agent isolation: a run the owner
// starts in the browser goes to the runner (the agent's user on the VM),
// which clones, runs the agent and the gate and bundles the branch; Baton
// imports only that branch, the item lands In review with the branch on
// Forgejo, and Merge pushes main, all without a worktree in Baton's repo.
func TestE2ERemoteRunner(t *testing.T) {
	x := newE2EWith(t, true)
	x.moveHome()
	if err := backlogAdd(x.srvEnv.db, x.srvGamma, "Add the remote thing"); err != nil {
		t.Fatal(err)
	}
	it := itemIn(t, x.srvGamma, "Add the remote thing")
	if code, body := x.browser("POST", "/api/runs/"+x.srvGamma.ID+"/"+it.ID, "{}"); code != 200 {
		t.Fatalf("run now: %d %s", code, body)
	}
	x.srv.d.Wait()

	run, err := dispatch.GetRun(x.srvEnv.db, x.srvGamma.ID, it.ID)
	if err != nil || run.State != dispatch.StateReview || itemIn(t, x.srvGamma, "Add the remote thing").Status != backlog.InReview {
		t.Fatalf("run = %+v %v", run, err)
	}
	if run.USD != 0.61 || run.Summary != "Added the remote thing." || run.Worktree != filepath.Join(x.agentHome, "work", run.ID, "repo") {
		t.Fatalf("run = %+v", run)
	}
	var gateRows int
	_ = x.srvEnv.db.QueryRow(`SELECT count(*) FROM gate_runs WHERE project_id = ?`, x.srvGamma.ID).Scan(&gateRows)
	if gateRows == 0 || !strings.Contains(run.Gates, "gitleaks") {
		t.Fatalf("the runner's gate is not recorded: %d rows, report %q", gateRows, run.Gates)
	}
	if wl := gitIn(t, x.srvGamma.Path, "worktree", "list", "--porcelain"); strings.Count(wl, "worktree ") != 1 {
		t.Fatalf("Baton made a worktree:\n%s", wl)
	}
	if _, err := os.Stat(run.Worktree); err == nil {
		t.Fatal("the runner left its clone")
	}
	if _, err := os.Stat(filepath.Join(x.agentHome, "out", run.ID+".bundle")); err == nil {
		t.Fatal("bundle not released after the import")
	}
	if _, err := os.Stat(filepath.Join(x.agentHome, "logs", run.ID, "agent.log")); err != nil {
		t.Fatalf("agent log: %v", err)
	}
	env, err := os.ReadFile(filepath.Join(x.agentHome, "agent-env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(env), "CLAUDE_CODE_OAUTH_TOKEN="+e2eClaudeToken) || strings.Contains(string(env), e2eToken) ||
		!strings.Contains(string(env), "HOME="+filepath.Join(x.agentHome, "work", run.ID, "home")+"\n") {
		t.Fatalf("agent env:\n%s", env)
	}
	// T-56: the agent's network tools go through Baton's allowlisting proxy, and the web tools are withheld.
	if !strings.Contains(string(env), "HTTPS_PROXY=http://127.0.0.1:") || !strings.Contains(string(env), "NO_PROXY=localhost,127.0.0.1,::1") ||
		strings.Contains(string(env), "HTTPS_PROXY=http://run:") {
		t.Fatalf("agent env lacks the egress proxy:\n%s", env)
	}
	if got := gitIn(t, x.bare(), "log", "-1", "--format=%s", run.Branch); got != "Add the remote thing" {
		t.Fatalf("agent branch on forgejo: %q", got)
	}

	// Merge from Baton's repo pushes main.
	if code, body := x.browser("POST", "/api/reviews/"+x.srvGamma.ID+"/"+it.ID+"/merge", "{}"); code != 200 {
		t.Fatalf("merge: %d %s", code, body)
	}
	if srvMain, fgMain := gitIn(t, x.srvGamma.Path, "rev-parse", "main"), gitIn(t, x.bare(), "rev-parse", "main"); srvMain != fgMain {
		t.Fatalf("forgejo main %s, server main %s", fgMain, srvMain)
	}
	if got := gitIn(t, x.bare(), "show", "main:remote.txt"); got != "remote work" {
		t.Fatalf("merged file on forgejo: %q", got)
	}
	if got := itemIn(t, x.srvGamma, "Add the remote thing").Status; got != backlog.Done {
		t.Fatalf("item after merge: %v", got)
	}

	// T-56: the merged run branch is deleted on Forgejo by the next sync round (main and other branches stay).
	if gitIn(t, x.bare(), "branch", "--list", run.Branch) == "" {
		t.Fatalf("the run branch %s is gone before the sync round", run.Branch)
	}
	if err := syncRound(context.Background(), x.srvEnv, x.srv.syncer, map[string]error{}, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("sync round: %v", err)
	}
	if got := gitIn(t, x.bare(), "branch", "--list", run.Branch); got != "" {
		t.Fatalf("the merged run branch is still on Forgejo: %q", got)
	}
	if got := gitIn(t, x.bare(), "rev-parse", "main"); got == "" {
		t.Fatal("main is gone")
	}

	// After a restart nothing is running: recovery asks the runner.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if ids, err := (&runner.Client{Socket: x.srvEnv.cfg.Server.RunnerSocket}).Alive(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("alive after the run: %v %v", ids, err)
	}
}
