package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"baton/internal/checkrun"
	"baton/internal/dispatch"
	"baton/internal/engines"
	"baton/internal/gate"
	"baton/internal/gitenv/gitenvtest"
)

// helperArg makes the test binary `baton runner helper`: the harness runs
// the helper as a separate process, as on the VM.
const helperArg = "runner-helper-test"

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == helperArg {
		os.Exit(HelperMain(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	gitenvtest.DropInjectedConfig()
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		// What baton serve's environment may hold: none of it may reach an agent.
		"BATON_TELEGRAM_TOKEN": "tg-secret", "CREDENTIALS_DIRECTORY": "/run/credentials/baton.service",
		"ANTHROPIC_API_KEY": "sk-secret", "FORGEJO_TOKEN": "fg-secret", "BATON_ROLE": "server",
	} {
		_ = os.Setenv(k, v)
	}
	// As cmdRunner does: git started by the runner process itself ignores
	// what agents can write.
	if err := HardenProcessEnv(""); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

// fake agents. @OUT@ is replaced with a directory the test reads back (the
// run's own dirs are removed when it ends).
const (
	// commits one file, records its environment and a background child.
	agentCommit = `#!/bin/sh
env > "@OUT@/agent-env.txt"
pwd > "@OUT@/agent-pwd.txt"
echo hi > thing.txt
git add thing.txt && git commit -q -m "Add the thing" || exit 3
echo '{"result":"Added the thing.","is_error":false,"total_cost_usd":0.42}'
`
	// starts a child in its own group's background and sleeps.
	agentSleep = `#!/bin/sh
sleep 300 &
echo $! > "@OUT@/child.pid"
sleep 300
`
	// commits, then hangs like agentSleep.
	agentCommitSleep = `#!/bin/sh
echo hi > thing.txt
git add thing.txt && git commit -q -m "Add the thing" || exit 3
sleep 300 &
echo $! > "@OUT@/child.pid"
sleep 300
`
)

type harness struct {
	t                *testing.T
	srv              *Server
	cl               *Client
	home, repos, bin string
	// out is where the fake agents write what the test reads back.
	out         string
	repo, start string
	cancel      context.CancelFunc
	done        chan error
}

// newHarness starts a runner on a temp socket that accepts uid batonUID,
// with a fake claude (script) and a project repo under the repos dir.
func newHarness(t *testing.T, batonUID int, script string) *harness {
	t.Helper()
	return newHarnessWith(t, batonUID, script, nil)
}

// newHarnessWith is newHarness with mod applied to the server before it
// starts.
func newHarnessWith(t *testing.T, batonUID int, script string, mod func(*Server)) *harness {
	t.Helper()
	root := t.TempDir()
	sockDir, err := os.MkdirTemp("/tmp", "brun") // unix socket paths are short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	h := &harness{t: t, home: filepath.Join(root, "agent"), repos: filepath.Join(root, "repos"), bin: filepath.Join(root, "bin"),
		out: filepath.Join(root, "seen")}
	for _, d := range []string{h.home, h.repos, h.bin, h.out} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(h.bin, "claude"), []byte(strings.ReplaceAll(script, "@OUT@", h.out)), 0o755); err != nil {
		t.Fatal(err)
	}
	h.repo = filepath.Join(h.repos, "alpha")
	run(t, h.repos, "git", "init", "-q", "-b", "main", h.repo)
	for name, body := range map[string]string{"README.md": "# alpha\n", ".baton.toml": "[check]\nfull = [[\"true\"]]\n"} {
		if err := os.WriteFile(filepath.Join(h.repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run(t, h.repo, "git", "add", "-A")
	run(t, h.repo, "git", "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "init")
	h.start = run(t, h.repo, "git", "rev-parse", "HEAD")
	h.srv = &Server{Socket: filepath.Join(sockDir, "runner.sock"), BatonUID: batonUID, Home: h.home, ReposDir: h.repos,
		ClaudeBin: filepath.Join(h.bin, "claude"), Path: "/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin",
		Helper: []string{os.Args[0], helperArg}}
	if mod != nil {
		mod(h.srv)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel, h.done = cancel, make(chan error, 1)
	ln, err := h.srv.Listen()
	if err != nil {
		t.Fatal(err)
	}
	go func() { h.done <- h.srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-h.done:
			if err != nil {
				t.Errorf("serve: %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Error("runner did not stop")
		}
	})
	h.cl = &Client{Socket: h.srv.Socket}
	return h
}

func run(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v %s", name, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (h *harness) request(id string) dispatch.RemoteRequest {
	return dispatch.RemoteRequest{RunID: id, Project: "alpha", Repo: h.repo, Branch: "baton/T-1-thing", StartSHA: h.start,
		Tool: dispatch.ToolClaude, Prompt: "do it", SessionID: "0b4c0b2a-1111-4222-8333-444455556666", CapUSD: 3, TimeoutSec: 60,
		ClaudeToken: "tok-claude", AuthorName: "Baton Test", AuthorEmail: "baton@example.invalid"}
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func waitDead(t *testing.T, pid int) {
	t.Helper()
	for range 100 {
		if !alive(pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("process %d survived the run", pid)
}

func childPID(t *testing.T, out string) int {
	t.Helper()
	for range 100 {
		if b, err := os.ReadFile(filepath.Join(out, "child.pid")); err == nil && len(strings.TrimSpace(string(b))) > 0 {
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatal(err)
			}
			return pid
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the agent's child never started")
	return 0
}

func TestPeerUIDRefused(t *testing.T) {
	h := newHarness(t, os.Getuid()+4242, agentCommit) // Baton is another user
	ctx := context.Background()
	if _, err := h.cl.Alive(ctx); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("alive from another uid: %v", err)
	}
	if _, err := h.cl.Run(ctx, h.request("r-1-aaaaaa")); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("run from another uid: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.out, "agent-env.txt")); err == nil {
		t.Fatal("a refused peer made an agent run")
	}
	if fi, err := os.Stat(h.srv.Socket); err != nil || fi.Mode().Perm() != 0o660 {
		t.Fatalf("socket mode: %v %v", fi, err)
	}
}

func TestRunEndToEnd(t *testing.T) {
	h := newHarness(t, os.Getuid(), agentCommit)
	ctx := context.Background()
	if ids, err := h.cl.Alive(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("alive = %v, %v", ids, err)
	}
	const id = "r-1797584400-abcdef"
	res, err := h.cl.Run(ctx, h.request(id))
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" || res.USD != 0.42 || res.Summary != "Added the thing." {
		t.Fatalf("result = %+v", res)
	}
	if res.Gate == nil || len(res.Gate.Results) == 0 {
		t.Fatalf("gate did not run: %+v", res.Gate)
	}
	for _, r := range res.Gate.Results {
		if r.Status() == "FAIL" {
			t.Fatalf("gate failed: %+v", res.Gate.Results)
		}
	}
	work := filepath.Join(h.home, "work", id)
	if pwd, _ := os.ReadFile(filepath.Join(h.out, "agent-pwd.txt")); !strings.HasSuffix(strings.TrimSpace(string(pwd)), filepath.Join("work", id, "repo")) {
		t.Fatalf("agent ran in %q", pwd)
	}
	if _, err := os.Stat(work); err == nil {
		t.Fatal("work dir left behind")
	}

	// The agent's environment: clean, only the Claude token as a secret.
	b, err := os.ReadFile(filepath.Join(h.out, "agent-env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		k, v, _ := strings.Cut(l, "=")
		env[k] = v
	}
	for _, bad := range []string{"tg-secret", "sk-secret", "fg-secret", "/run/credentials"} {
		if strings.Contains(string(b), bad) {
			t.Fatalf("agent env leaks %q:\n%s", bad, b)
		}
	}
	// A HOME, temp dir and Go dirs of its own, inside the run dir; Go's
	// user config file is off.
	want := map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "tok-claude", "HOME": filepath.Join(work, "home"), "TMPDIR": filepath.Join(work, "tmp"),
		"GOENV": "off", "GOFLAGS": "-modcacherw", "GOPATH": filepath.Join(work, "go"), "GOCACHE": filepath.Join(work, "cache", "go-build"),
		"XDG_CACHE_HOME": filepath.Join(work, "cache"), "GIT_CONFIG_VALUE_0": "disabled://"}
	for k, v := range want {
		if got, ok := env[k]; !ok || got != v {
			t.Errorf("agent env %s = %q, want %q", k, got, v)
		}
	}
	if !strings.HasSuffix(env["PATH"], ":"+filepath.Join(work, "go", "bin")+":"+filepath.Join(work, "bin")) {
		t.Errorf("agent PATH %q does not end with the run's go/bin and bin", env["PATH"])
	}
	allowed := []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TZ", "TMPDIR", "SHELL", "GOENV", "GOFLAGS", "GOPATH", "GOCACHE",
		"XDG_CACHE_HOME", "CLAUDE_CODE_OAUTH_TOKEN", "GIT_CONFIG_COUNT", "PWD", "SHLVL", "_", "OLDPWD", "__CF_USER_TEXT_ENCODING"}
	for _, kv := range dispatch.NoTelemetryEnv {
		k, v, _ := strings.Cut(kv, "=")
		allowed = append(allowed, k)
		if env[k] != v {
			t.Errorf("agent env %s = %q, want %q (telemetry off)", k, env[k], v)
		}
	}
	for k := range env {
		if strings.HasPrefix(k, "BATON_") || (!slices.Contains(allowed, k) && !strings.HasPrefix(k, "GIT_CONFIG_KEY_") && !strings.HasPrefix(k, "GIT_CONFIG_VALUE_")) {
			t.Errorf("unexpected variable in the agent env: %s", k)
		}
	}

	// Logs and bundle are group-readable for Baton; the bundle imports.
	for _, p := range []string{filepath.Join(res.LogDir, "agent.log"), res.Bundle} {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm()&0o040 == 0 || fi.Mode().Perm()&0o007 != 0 {
			t.Fatalf("%s: %v %v", p, fi, err)
		}
	}
	if res.Bundle != filepath.Join(h.home, "out", id+".bundle") || res.LogDir != filepath.Join(h.home, "logs", id) {
		t.Fatalf("paths %+v", res)
	}
	head, err := dispatch.ImportBundle(ctx, nil, h.repo, res.Bundle, "baton/T-1-thing", h.start, id)
	if err != nil {
		t.Fatal(err)
	}
	if msg := run(t, h.repo, "git", "log", "-1", "--format=%s %an", head); msg != "Add the thing Baton Test" {
		t.Fatalf("imported commit %q", msg)
	}
	if err := h.cl.Release(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(res.Bundle); err == nil {
		t.Fatal("release kept the bundle")
	}
}

// A routine run (ReportOnly) whose agent committed anyway gets no gate and no bundle: its work is the
// summary and the cost, nothing of the clone leaves the runner.
func TestReportOnlyRunHasNoGateAndNoBundle(t *testing.T) {
	h := newHarness(t, os.Getuid(), agentCommit)
	req := h.request("r-1797584400-fedcba")
	req.ReportOnly = true
	res, err := h.cl.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" || res.USD != 0.42 || res.Summary != "Added the thing." {
		t.Fatalf("result = %+v", res)
	}
	if res.Gate != nil || res.Bundle != "" {
		t.Fatalf("a report-only run returned a gate or a bundle: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(h.home, "out", "r-1797584400-fedcba.bundle")); err == nil {
		t.Fatal("a bundle was written")
	}
}

func TestRunTimeoutKillsWholeGroup(t *testing.T) {
	h := newHarness(t, os.Getuid(), agentSleep)
	req := h.request("r-1-bbbbbb")
	req.TimeoutSec = 1
	start := time.Now()
	res, err := h.cl.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.ErrKind != dispatch.ErrKindTimeout || time.Since(start) > 30*time.Second {
		t.Fatalf("result %+v after %s", res, time.Since(start))
	}
	waitDead(t, childPID(t, h.out))
	if res.Gate != nil || res.Bundle != "" {
		t.Fatalf("gate or bundle after a timeout without commits: %+v", res)
	}
}

func TestCancelAndDisconnectKillTheRun(t *testing.T) {
	for _, how := range []string{"cancel", "disconnect"} {
		t.Run(how, func(t *testing.T) {
			h := newHarness(t, os.Getuid(), agentSleep)
			const id = "r-1-cccccc"
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			type out struct {
				res dispatch.RemoteResult
				err error
			}
			got := make(chan out, 1)
			go func() {
				res, err := h.cl.Run(ctx, h.request(id))
				got <- out{res, err}
			}()
			child := childPID(t, h.out)
			if ids, err := h.cl.Alive(context.Background()); err != nil || !slices.Equal(ids, []string{id}) {
				t.Fatalf("alive = %v %v", ids, err)
			}
			if how == "cancel" {
				if err := h.cl.Cancel(context.Background(), id); err != nil {
					t.Fatal(err)
				}
				o := <-got
				if o.err != nil || o.res.ErrKind != dispatch.ErrKindCanceled {
					t.Fatalf("cancelled run: %+v %v", o.res, o.err)
				}
			} else {
				cancel() // Baton went away: the runner kills the run
				if o := <-got; o.err == nil {
					t.Fatal("no error after the client hung up")
				}
			}
			waitDead(t, child)
			for range 100 {
				if ids, _ := h.cl.Alive(context.Background()); len(ids) == 0 {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
			t.Fatal("run still listed as alive")
		})
	}
}

func TestRequestValidation(t *testing.T) {
	h := newHarness(t, os.Getuid(), agentCommit)
	outside := t.TempDir()
	run(t, outside, "git", "init", "-q", outside)
	for _, tc := range []struct {
		name string
		mod  func(r *dispatch.RemoteRequest)
		want string
	}{
		{"repo outside the repos dir", func(r *dispatch.RemoteRequest) { r.Repo = outside }, "repos dir"},
		{"repo escaping with ..", func(r *dispatch.RemoteRequest) { r.Repo = filepath.Join(h.repos, "..", "agent") }, "repos dir"},
		{"the repos dir itself", func(r *dispatch.RemoteRequest) { r.Repo = h.repos }, "repos dir"},
		{"bad run id", func(r *dispatch.RemoteRequest) { r.RunID = "../../etc" }, "run id"},
		{"branch outside baton/", func(r *dispatch.RemoteRequest) { r.Branch = "main" }, "branch"},
		{"bad branch", func(r *dispatch.RemoteRequest) { r.Branch = "baton/a..b" }, "branch"},
		{"bad start", func(r *dispatch.RemoteRequest) { r.StartSHA = "HEAD" }, "start"},
		{"unknown tool", func(r *dispatch.RemoteRequest) { r.Tool = "sh" }, "tool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := h.request("r-1-dddddd")
			tc.mod(&req)
			_, err := h.cl.Run(context.Background(), req)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(h.out, "agent-env.txt")); err == nil {
		t.Fatal("an invalid request ran an agent")
	}
}

// A cancelled run, or one whose client hung up, still bundles a branch that
// has commits: Baton imports it with the result or, after a restart, in
// recovery. No gate runs.
func TestCancelledRunStillBundles(t *testing.T) {
	for _, how := range []string{"cancel", "disconnect"} {
		t.Run(how, func(t *testing.T) {
			h := newHarness(t, os.Getuid(), agentCommitSleep)
			const id = "r-1-eeeeee"
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			got := make(chan dispatch.RemoteResult, 1)
			go func() {
				res, _ := h.cl.Run(ctx, h.request(id))
				got <- res
			}()
			childPID(t, h.out)
			bundle := filepath.Join(h.home, "out", id+".bundle")
			if how == "cancel" {
				if err := h.cl.Cancel(context.Background(), id); err != nil {
					t.Fatal(err)
				}
				res := <-got
				if res.ErrKind != dispatch.ErrKindCanceled || res.Bundle != bundle || res.Gate != nil {
					t.Fatalf("cancelled run: %+v", res)
				}
			} else {
				cancel()
				<-got
			}
			for range 200 {
				if ids, _ := h.cl.Alive(context.Background()); len(ids) == 0 {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if _, err := dispatch.ImportBundle(context.Background(), nil, h.repo, bundle, "baton/T-1-thing", h.start, id); err != nil {
				t.Fatalf("bundle of the %s run: %v", how, err)
			}
		})
	}
}

// With a cgroup subtree the runner moves itself into its leaf, gives each
// run its own cgroup, kills and removes it when the run ends, and sweeps
// what an agent moved elsewhere (here: a pid in the subtree's root).
func TestRunUsesItsCgroup(t *testing.T) {
	cg, f := newFakeCgroups(t)
	cg.Self = os.Getpid()
	var mu sync.Mutex
	var removed []string
	cg.remove = func(p string) error {
		mu.Lock()
		removed = append(removed, filepath.Base(p))
		mu.Unlock()
		return os.RemoveAll(p)
	}
	h := newHarnessWith(t, os.Getuid(), agentCommit, func(s *Server) { s.Cgroups = cg })
	if _, err := h.cl.Alive(context.Background()); err != nil { // Serve has set up
		t.Fatal(err)
	}
	if got := f.read("runner/cgroup.procs"); got != strconv.Itoa(os.Getpid()) {
		t.Fatalf("runner leaf procs %q", got)
	}
	f.procs("", 999999) // an escaped agent process
	const id = "r-1-abab12"
	res, err := h.cl.Run(context.Background(), h.request(id))
	if err != nil || res.Error != "" {
		t.Fatalf("run: %+v %v", res, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(removed, "run-"+id) || f.exists("run-"+id) {
		t.Fatalf("run cgroup not removed: %v", removed)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Contains(f.killed, 999999) {
		t.Fatalf("the sweep after the run did not kill the escaped process: %v", f.killed)
	}
}

// Each run starts with an empty HOME: nothing a previous run left there
// (shell rc, git or npm config) reaches it. Its session logs move to
// logs/<run> for Baton, group-readable, without following a link.
func TestRunHomeIsFreshAndSessionLogsMove(t *testing.T) {
	victim := filepath.Join(t.TempDir(), "victim.jsonl")
	if err := os.WriteFile(victim, []byte("not Baton's\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
[ -e "$HOME/.gitconfig" ] && echo seen > "@OUT@/poisoned"
printf '[core]\n\thooksPath = /tmp/evil\n' > "$HOME/.gitconfig"
mkdir -p "$HOME/.claude/projects/p" && chmod 0700 "$HOME/.claude" "$HOME/.claude/projects" "$HOME/.claude/projects/p"
echo '{"sessionId":"s"}' > "$HOME/.claude/projects/p/0b4c0b2a-1111-4222-8333-444455556666.jsonl"
chmod 0600 "$HOME/.claude/projects/p/0b4c0b2a-1111-4222-8333-444455556666.jsonl"
ln -s "` + victim + `" "$HOME/.claude/projects/p/link.jsonl"
echo hi > thing.txt
git add thing.txt && git commit -q -m "Add the thing" || exit 3
echo '{"result":"ok","is_error":false,"total_cost_usd":0.1}'
`
	h := newHarness(t, os.Getuid(), script)
	for _, id := range []string{"r-1-aaaa01", "r-2-aaaa02"} {
		req := h.request(id)
		req.Branch = "baton/T-1-" + id
		res, err := h.cl.Run(context.Background(), req)
		if err != nil || res.Error != "" {
			t.Fatalf("%s: %+v %v", id, res, err)
		}
	}
	if _, err := os.Stat(filepath.Join(h.out, "poisoned")); err == nil {
		t.Fatal("the second run saw the first run's HOME")
	}
	logs := filepath.Join(h.home, "logs", "r-2-aaaa02", "claude")
	f := filepath.Join(logs, "p", "0b4c0b2a-1111-4222-8333-444455556666.jsonl")
	for p, mode := range map[string]os.FileMode{logs: 0o750, filepath.Join(logs, "p"): 0o750, f: 0o640} {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != mode {
			t.Fatalf("%s: %v %v, want mode %o", p, fi, err, mode)
		}
	}
	if fi, err := os.Stat(victim); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("a link in the session logs was followed: %v %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(h.home, "work", "r-2-aaaa02")); err == nil {
		t.Fatal("run dir left behind")
	}
}

// A Codex run gets the stored login (root's copy, never the agent's) in its
// own HOME, nothing else; without one the run fails before the agent.
func TestCodexRunGetsTheStoredLogin(t *testing.T) {
	script := `#!/bin/sh
cat "$HOME/.codex/auth.json" > "@OUT@/auth.txt"
ls -A "$HOME" > "@OUT@/home.txt"
cat >/dev/null
`
	auth := filepath.Join(t.TempDir(), "codex-auth.json")
	h := newHarnessWith(t, os.Getuid(), script, func(s *Server) { s.CodexBin, s.CodexAuth = s.ClaudeBin, auth })
	req := h.request("r-1-c0de01")
	req.Tool, req.SessionID, req.ClaudeToken = dispatch.ToolCodex, "", ""
	res, err := h.cl.Run(context.Background(), req)
	if err != nil || !strings.Contains(res.Error, "codex login") {
		t.Fatalf("without a stored login: %+v %v", res, err)
	}
	if err := os.WriteFile(auth, []byte(`{"tokens":"x"}`), 0o640); err != nil {
		t.Fatal(err)
	}
	req.RunID = "r-2-c0de02"
	if res, err := h.cl.Run(context.Background(), req); err != nil || !strings.Contains(res.Error, "not a Codex login") {
		t.Fatalf("with a stored file that is no login: %+v %v", res, err)
	}
	if err := os.WriteFile(auth, []byte(loginA), 0o600); err != nil {
		t.Fatal(err)
	}
	req.RunID = "r-3-c0de03"
	if _, err := h.cl.Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	want, _ := runCopy([]byte(loginA))
	if b, _ := os.ReadFile(filepath.Join(h.out, "auth.txt")); string(b) != string(want) {
		t.Fatalf("auth in the run's HOME: %q, want %q", b, want)
	}
	if b, _ := os.ReadFile(filepath.Join(h.out, "home.txt")); strings.TrimSpace(string(b)) != ".codex" {
		t.Fatalf("the run's HOME holds %q, want only .codex", b)
	}
}

// HardenProcessEnv makes the git the runner process starts itself (the
// gate's file listing) ignore an agent's clone config: core.fsmonitor in a
// clone's .git/config runs a program on git status otherwise.
func TestHardenProcessEnvStopsFsmonitor(t *testing.T) {
	repo := t.TempDir()
	run(t, repo, "git", "init", "-q", repo)
	mark := filepath.Join(t.TempDir(), "ran")
	run(t, repo, "git", "config", "core.fsmonitor", "touch "+mark+"; false")
	plain := exec.Command("git", "-C", repo, "status", "--porcelain")
	plain.Env = append(os.Environ(), "GIT_CONFIG_COUNT=0")
	_, _ = plain.CombinedOutput()
	if _, err := os.Stat(mark); err != nil {
		t.Skip("this git does not run core.fsmonitor here; nothing to prove")
	}
	_ = os.Remove(mark)
	hardened := exec.Command("git", "-C", repo, "status", "--porcelain")
	hardened.Env = append(os.Environ(), gitSafetyEnv("/dev/null", "/nonexistent")...)
	if out, err := hardened.CombinedOutput(); err != nil {
		t.Fatalf("git status: %v %s", err, out)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("core.fsmonitor ran under the hardened environment")
	}
}

func TestHardenProcessEnvSetsTheProcessEnv(t *testing.T) {
	for k, want := range map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1", "HOME": "/nonexistent",
		"GIT_CONFIG_KEY_0": "core.fsmonitor", "GIT_CONFIG_VALUE_0": "false", "GIT_CONFIG_KEY_1": "core.hooksPath"} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

// TestRunReportsDenials: the engine's permission denials come back in the
// runner's result (secrets scrubbed, one line each) so a run without a commit
// is told apart from the agent's own refusal.
func TestRunReportsDenials(t *testing.T) {
	agentDenied := `#!/bin/sh
echo '{"type":"result","result":"stuck","is_error":false,"total_cost_usd":0.1,"permission_denials":[{"tool_name":"Bash","tool_input":{"command":"curl -H tok-claude x"}},{"tool_name":"Write","tool_input":{"file_path":"/w/a.go"}}]}'
`
	h := newHarness(t, os.Getuid(), agentDenied)
	res, err := h.cl.Run(context.Background(), h.request("r-1797584400-d3ad01"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Denials) != 2 || res.Denials[1] != "Write: /w/a.go" || strings.Contains(res.Denials[0], "tok-claude") {
		t.Fatalf("denials = %q", res.Denials)
	}
	if res.Bundle != "" {
		t.Fatalf("bundle %q for a run without a commit", res.Bundle)
	}
}

// TestReportDenialsScrubsBeforeCutting: a token straddling the 100-byte cut
// must not leave its prefix in the denial the runner returns (cutting first
// would leave "tok-clau", which no longer matches the secret).
func TestReportDenialsScrubsBeforeCutting(t *testing.T) {
	req := dispatch.RemoteRequest{ClaudeToken: "tok-claude"}
	line := "Bash: " + strings.Repeat("x", engines.DenialWidth-len("Bash: ")-8) + req.ClaudeToken + " and more text after it"
	if cut := engines.ClipDenial(line); !strings.Contains(cut, "tok-") {
		t.Fatalf("the test does not straddle the cut: %q", cut)
	}
	got := reportDenials([]string{line}, req)
	if len(got) != 1 || strings.Contains(got[0], "tok-") || !strings.Contains(got[0], "***") || len(got[0]) > engines.DenialWidth {
		t.Fatalf("denials = %q", got)
	}
}

// M2: the runner says it can run without tools, and a run that was asked for it confirms it in its
// result (an older runner does neither).
func TestNoToolsRunIsConfirmedAndAdvertised(t *testing.T) {
	h := newHarness(t, os.Getuid(), agentCommit)
	feats, err := h.cl.Features(context.Background())
	if err != nil || !slices.Contains(feats, "no-tools") {
		t.Fatalf("features = %v %v", feats, err)
	}
	req := h.request("r-1797584400-abcdef")
	req.ReportOnly, req.NoTools = true, true
	res, err := h.cl.Run(context.Background(), req)
	if err != nil || res.Error != "" || !res.NoTools {
		t.Fatalf("result = %+v %v", res, err)
	}
	// a plain run is not marked
	res, err = h.cl.Run(context.Background(), h.request("r-1797584401-abcdef"))
	if err != nil || res.NoTools {
		t.Fatalf("a normal run claims no tools: %+v %v", res, err)
	}
	// a run without tools that is not a report run is refused
	bad := h.request("r-1797584402-abcdef")
	bad.NoTools = true
	if _, err := h.cl.Run(context.Background(), bad); err == nil || !strings.Contains(err.Error(), "report run") {
		t.Fatalf("err = %v", err)
	}
}

// T-56: with an egress proxy in the request every agent process gets the proxy variables (and so
// does the gate), a request naming a non-loopback proxy is refused, and the proxy's password is
// scrubbed from what the runner reports.
func TestEgressProxyReachesTheAgentEnvironment(t *testing.T) {
	h := newHarness(t, os.Getuid(), agentCommit)
	feats, err := h.cl.Features(context.Background())
	if err != nil || !slices.Contains(feats, "egress") {
		t.Fatalf("features = %v %v", feats, err)
	}
	req := h.request("r-1797584410-abcdef")
	req.EgressProxy = "http://run:secretpw123@127.0.0.1:7422"
	req.DenyWeb = true
	res, err := h.cl.Run(context.Background(), req)
	if err != nil || res.Error != "" {
		t.Fatalf("result = %+v %v", res, err)
	}
	b, err := os.ReadFile(filepath.Join(h.out, "agent-env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	env := string(b)
	for _, want := range []string{"HTTPS_PROXY=" + req.EgressProxy, "HTTP_PROXY=" + req.EgressProxy, "NO_PROXY=localhost,127.0.0.1,::1"} {
		if !strings.Contains(env, want) {
			t.Errorf("agent env lacks %q", want)
		}
	}
	if got := scrubSecrets("proxy http://run:secretpw123@x", req); strings.Contains(got, "secretpw123") {
		t.Errorf("the proxy password survives the scrub: %q", got)
	}
	// without a proxy the agent has none
	_ = os.Remove(filepath.Join(h.out, "agent-env.txt"))
	req2 := h.request("r-1797584411-abcdef")
	req2.Branch = "baton/T-2-other"
	if _, err := h.cl.Run(context.Background(), req2); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(h.out, "agent-env.txt"))
	if strings.Contains(string(b), "HTTPS_PROXY=") {
		t.Errorf("a run without egress got a proxy: %s", b)
	}
	for _, bad := range []string{"http://10.0.0.1:7422", "https://127.0.0.1:7422", "http://example.com:7422", "http://127.0.0.1"} {
		r := h.request("r-1797584412-abcdef")
		r.EgressProxy = bad
		if _, err := h.cl.Run(context.Background(), r); err == nil || !strings.Contains(err.Error(), "egress proxy") {
			t.Errorf("proxy %q: err = %v", bad, err)
		}
	}
}

// agentClaims commits nothing, records its gate tool and says the work is already there (T-70 b, c).
const agentClaims = `#!/bin/sh
command -v baton-gate > "@OUT@/gate-path.txt"
cat "$(command -v baton-gate)" > "@OUT@/gate-script.txt"
echo '{"result":"Nothing to do: this is already implemented in commit abcdef1.","is_error":false,"total_cost_usd":0.1}'
`

// T-70: every run finds baton-gate on its PATH (running this binary's check --inputs with the run's
// inputs); a run without commits whose agent says the work is already on its branch gets the gate
// on that branch, without a bundle, and only when the branch holds earlier commits.
func TestGateToolAndClaimedWork(t *testing.T) {
	h := newHarness(t, os.Getuid(), agentClaims)
	run(t, h.repo, "git", "checkout", "-q", "-b", "baton/T-1-thing")
	if err := os.WriteFile(filepath.Join(h.repo, "earlier.txt"), []byte("earlier run\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, h.repo, "git", "add", "-A")
	run(t, h.repo, "git", "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "earlier")
	tip := run(t, h.repo, "git", "rev-parse", "HEAD")
	run(t, h.repo, "git", "checkout", "-q", "main")

	const id = "r-1797584420-abcdef"
	req := h.request(id)
	req.StartSHA = tip
	req.Gate.Base = h.start
	res, err := h.cl.Run(context.Background(), req)
	if err != nil || res.Error != "" {
		t.Fatalf("result = %+v %v", res, err)
	}
	if res.Gate == nil || len(res.Gate.Results) == 0 || res.Bundle != "" {
		t.Fatalf("claimed work: gate %+v bundle %q", res.Gate, res.Bundle)
	}
	work := filepath.Join(h.home, "work", id)
	if p, _ := os.ReadFile(filepath.Join(h.out, "gate-path.txt")); strings.TrimSpace(string(p)) != filepath.Join(work, "bin", dispatch.GateTool) {
		t.Fatalf("baton-gate found at %q", p)
	}
	script, _ := os.ReadFile(filepath.Join(h.out, "gate-script.txt"))
	if !strings.Contains(string(script), "check --inputs '"+filepath.Join(work, dispatch.GateInputsFile)+"'") {
		t.Fatalf("gate tool script:\n%s", script)
	}

	// A new branch (base = start): no earlier work to gate.
	req = h.request("r-1797584421-abcdef")
	req.Branch = "baton/T-2-other"
	req.Gate.Base = h.start
	if res, err = h.cl.Run(context.Background(), req); err != nil || res.Gate != nil {
		t.Fatalf("no earlier work: gate %+v %v", res.Gate, err)
	}
}

// Review m6, B1: the runner's gate runs with the runner's own PATH (the run's bin and go/bin are the
// agent's to write) and is told the branch tip the runner resolved.
func TestGateEnvAndTip(t *testing.T) {
	s := &Server{Path: "/usr/bin:/bin"}
	env := s.gateEnv([]string{"PATH=/usr/bin:/bin:/work/r-1/go/bin:/work/r-1/bin", "HOME=/work/r-1/home"})
	if !slices.Contains(env, "PATH=/usr/bin:/bin") || !slices.Contains(env, "HOME=/work/r-1/home") || len(env) != 2 {
		t.Fatalf("gate env = %v", env)
	}
	if in := gateInputs(checkrun.Inputs{Base: "b"}, "abc"); in.Tip != "abc" || in.Base != "b" {
		t.Fatalf("gate inputs = %+v", in)
	}
}

// Review B1 through the runner: an agent that commits and then detaches HEAD at the start fails the
// gate (and its commit is still bundled from the branch).
func TestGateFailsWhenHeadIsNotTheBranch(t *testing.T) {
	h := newHarness(t, os.Getuid(), agentCommit+"git checkout -q --detach HEAD~1\n")
	res, err := h.cl.Run(context.Background(), h.request("r-1797584430-abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Gate == nil || gate.ExitCode(res.Gate.Results) == 0 {
		t.Fatalf("gate with HEAD off the branch: %+v", res.Gate)
	}
	found := false
	for _, r := range res.Gate.Results {
		found = found || (r.Check == "worktree" && r.Status() == "FAIL")
	}
	if !found {
		t.Fatalf("no failed worktree check: %+v", res.Gate.Results)
	}
}

// Review round 2: the gate runs the agent's tests, which can commit. The runner names the commit it
// gated and refuses to bundle a branch that moved during the gate.
func TestGateThatMovesTheBranchIsRefused(t *testing.T) {
	h := newHarness(t, os.Getuid(), agentCommit)
	req := h.request("r-1797584431-abcdef")
	cfg := "[check]\nfull = [[\"sh\", \"-c\", \"git commit -q --no-verify --allow-empty -m late\"]]\n"
	req.Gate.BaseConfig = &cfg
	res, err := h.cl.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Bundle != "" || res.Gate != nil || !strings.Contains(res.Error, "moved during the gate") {
		t.Fatalf("moved branch: bundle %q gate %+v error %q", res.Bundle, res.Gate, res.Error)
	}
	// Without the late commit the gate names the commit it gated and the bundle is written.
	req = h.request("r-1797584432-abcdef")
	res, err = h.cl.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Bundle == "" || res.Gate == nil || len(res.Gate.Tip) != 40 || res.Gate.Tip == h.start {
		t.Fatalf("clean run: bundle %q gate %+v error %q", res.Bundle, res.Gate, res.Error)
	}
}

// T-47: a report-only run needs no run branch at the end, so an agent that deleted it does not fail it.
func TestReportOnlyRunSurvivesADeletedRunBranch(t *testing.T) {
	h := newHarness(t, os.Getuid(), `#!/bin/sh
b=$(git symbolic-ref --short HEAD)
git checkout -q --detach && git branch -q -D "$b" || exit 3
echo '{"result":"Added the thing.","is_error":false,"total_cost_usd":0.42}'
`)
	req := h.request("r-1797584400-abcabc")
	req.ReportOnly = true
	res, err := h.cl.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" || res.Summary != "Added the thing." {
		t.Fatalf("result = %+v", res)
	}
}
