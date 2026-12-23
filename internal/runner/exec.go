package runner

import (
	"baton/internal/egress"
	"baton/internal/gomodcache"
	"baton/internal/safego"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"baton/internal/checkrun"
	"baton/internal/dispatch"
	"baton/internal/engines"
	"baton/internal/gate"
	"baton/internal/gitenv"
)

// runIDPattern is dispatch's run id (r-<unix>-<hex>).
var runIDPattern = regexp.MustCompile(`^r-[0-9]+-[0-9a-f]+$`)

func validRunID(id string) bool { return runIDPattern.MatchString(id) }

var shaPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// validate refuses a request that is not what Baton sends: the runner
// clones only Baton's repos and writes only below its home.
func (s *Server) validate(r dispatch.RemoteRequest) error {
	if !validRunID(r.RunID) {
		return fmt.Errorf("bad run id %q", r.RunID)
	}
	repos := filepath.Clean(s.ReposDir)
	repo := filepath.Clean(r.Repo)
	if rel, err := filepath.Rel(repos, repo); err != nil || !filepath.IsAbs(r.Repo) || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.Contains(rel, string(filepath.Separator)) {
		return fmt.Errorf("repo %q is not a project below the repos dir %s", r.Repo, repos)
	}
	if !strings.HasPrefix(r.Branch, "baton/") {
		return fmt.Errorf("branch %q is not a baton/ branch", r.Branch)
	}
	if !validBranch(r.Branch) {
		return fmt.Errorf("bad branch name %q", r.Branch)
	}
	if !shaPattern.MatchString(r.StartSHA) {
		return fmt.Errorf("bad start commit %q", r.StartSHA)
	}
	if err := validateEngine(r); err != nil {
		return err
	}
	if err := validateAgentTools(r); err != nil {
		return err
	}
	if r.EgressProxy != "" {
		if err := egress.ValidProxyURL(r.EgressProxy); err != nil {
			return err
		}
	}
	if r.TimeoutSec < 0 || r.CapUSD < 0 {
		return errors.New("bad timeout or cap")
	}
	return nil
}

// runPaths are one run's places. The run dir (the runner's, 0770 group
// agent user) holds the clone, the run's own HOME, temp dir and Go dirs,
// all the agent user's, and goes when the run ends; logs and the bundle
// are the runner's and stay for Baton (group baton on the VM).
type runPaths struct {
	dir, repo, home, tmp, logs, bundle string
}

func (s *Server) paths(id string) runPaths {
	dir := filepath.Join(s.Home, "work", id)
	return runPaths{dir: dir, repo: filepath.Join(dir, "repo"), home: filepath.Join(dir, "home"), tmp: filepath.Join(dir, "tmp"),
		logs: filepath.Join(s.Home, "logs", id), bundle: filepath.Join(s.Home, "out", id+".bundle")}
}

// execute runs one request; every process it starts is born in rc (nil =
// no cgroup) as the agent user. Every failure lands in the result.
func (s *Server) execute(ctx context.Context, req dispatch.RemoteRequest, rc *RunCgroup) (res dispatch.RemoteResult) {
	p := s.paths(req.RunID)
	res = dispatch.RemoteResult{LogDir: p.logs}
	fail := func(err error) dispatch.RemoteResult {
		res.Error = oneLine(err.Error())
		return res
	}
	for _, dir := range []string{filepath.Dir(p.dir), filepath.Dir(p.logs), filepath.Dir(p.bundle)} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fail(err)
		}
	}
	if err := os.Mkdir(p.logs, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
		return fail(err)
	}
	if _, err := os.Lstat(p.dir); err == nil {
		return fail(fmt.Errorf("work dir %s exists", p.dir))
	}
	// The agent user writes in the run dir through the group work/ hands
	// down (setgid); the runner keeps the directory itself.
	if err := os.Mkdir(p.dir, 0o770); err != nil {
		return fail(err)
	}
	if err := os.Chmod(p.dir, 0o770); err != nil {
		return fail(err)
	}
	prep := s.runPrep(rc)
	// What follows the agent runs even when the run was cancelled: the
	// branch is bundled, the logs kept and the run dir removed.
	after := context.WithoutCancel(ctx)
	defer func() { _ = s.removeRunDir(after, prep, p.dir) }()
	defer shareLogs(p.logs)
	// A Codex run gets a copy of the stored login without its refresh
	// token (codexLoginForRun); nothing of the login comes back from the run.
	var auth []byte
	if req.Tool == dispatch.ToolCodex && s.CodexAuth != "" {
		var err error
		if auth, err = s.codexLoginForRun(ctx, req.Timeout()); err != nil {
			return fail(err)
		}
	}
	if err := s.agentStep(ctx, prep, opSetup, p.dir, bytes.NewReader(auth), nil); err != nil {
		return fail(fmt.Errorf("run dir: %w", err))
	}
	if op := map[string]string{engines.Antigravity: opAgy, engines.Claude: opClaude}[req.Tool]; op != "" {
		if err := s.agentStep(ctx, prep, op, p.dir, nil, nil); err != nil {
			return fail(fmt.Errorf("run home: %w", err))
		}
	}
	collected := false
	collect := func() {
		if !collected {
			collected = true
			s.collect(after, prep, req, p, &res)
		}
	}
	defer collect()
	if !req.ReportOnly {
		if b, err := json.Marshal(gateInput{Inputs: req.Gate}); err == nil {
			if err := s.agentStep(ctx, prep, opGateTool, p.dir, bytes.NewReader(b), nil); err != nil {
				s.log().Warn("runner: no gate tool for the agent", "run", req.RunID, "err", err)
			}
		}
	}

	gitEnv := s.gitEnv()
	git := func(dir string, args ...string) (string, error) { return runGit(ctx, prep, gitEnv, dir, args...) }
	work := p.repo
	// The repo belongs to user baton: name it safe for this clone only.
	if _, err := git(p.dir, "-c", "safe.directory="+filepath.Clean(req.Repo), "-c", "safe.directory="+filepath.Join(filepath.Clean(req.Repo), ".git"),
		"clone", "--quiet", "--no-hardlinks", "--no-checkout", "--", req.Repo, work); err != nil {
		return fail(fmt.Errorf("clone: %w", err))
	}
	if _, err := git(work, "checkout", "--quiet", "-b", req.Branch, req.StartSHA); err != nil {
		return fail(fmt.Errorf("branch: %w", err))
	}
	for k, v := range map[string]string{"user.name": req.AuthorName, "user.email": req.AuthorEmail} {
		if v == "" {
			continue
		}
		if _, err := git(work, "config", k, v); err != nil {
			return fail(err)
		}
	}
	remotes, err := git(work, "remote")
	if err != nil {
		return fail(fmt.Errorf("push guard: %w", err))
	}
	env := dispatch.PushGuard(s.runEnv(p, req), strings.Fields(remotes))

	pgid := 0
	spec := dispatch.RunSpec{RunID: req.RunID, Tool: req.Tool, Model: req.Model, Worktree: work, Prompt: req.Prompt,
		SessionID: req.SessionID, LogDir: p.logs, CapUSD: req.CapUSD, Timeout: req.Timeout(), Env: env,
		OnStart: func(pid int) { pgid = pid }, Prepare: prep, SummaryFile: filepath.Join(p.dir, "summary.md"),
		Profile: req.Profile, EngineEnv: req.EngineEnv, Price: req.Price, UserSettingsOnly: req.Tool == engines.Claude, NoTools: req.NoTools, DenyWeb: req.DenyWeb,
		AgentTools: agentToolsSpec(req)}
	out := s.agentFor(req).Run(ctx, spec)
	s.killRun(rc, pgid)
	res.USD, res.Summary, res.Usage = out.USD, scrubSecrets(out.Summary, req), out.Usage
	res.NoTools = req.NoTools // validate allowed it only for Claude, whose engine started with no tools
	res.Denials = reportDenials(out.Denials, req)
	if out.Err != nil {
		res.Error = oneLine(scrubSecrets(out.Err.Error(), req))
		switch {
		case errors.Is(out.Err, context.DeadlineExceeded):
			res.ErrKind = dispatch.ErrKindTimeout
		case errors.Is(out.Err, context.Canceled):
			res.ErrKind = dispatch.ErrKindCanceled
		}
	}
	if req.ReportOnly {
		return res // a routine run whose work is its report: no run branch needed, no gate, no bundle
	}
	// A cancelled run (or one whose client hung up) still bundles its
	// commits: Baton imports them with the result or, after a restart, in
	// recovery. The git calls below outlive ctx (runGit).
	head, err := git(work, "rev-parse", "--verify", "refs/heads/"+req.Branch)
	if err != nil {
		if res.Error == "" {
			res.Error = "the run branch is gone: " + oneLine(err.Error())
		}
		return res
	}
	if head == req.StartSHA {
		if req.Tool == dispatch.ToolCodex {
			collect() // Codex's last message comes with the export: read it before judging the claim
		}
		// No commit. When the agent says the work is already there and the branch holds an earlier
		// run's commits (T-70 c), the gate runs on them, so Baton can send that work to review; no bundle.
		if out.Err == nil && ctx.Err() == nil && req.Gate.Base != "" && req.Gate.Base != req.StartSHA && dispatch.ClaimsAlreadyDone(res.Summary) {
			res.Gate = s.gateAt(ctx, prep, p, rc, req, head, env)
			if moved := movedSince(git, work, req.Branch, head); moved != "" {
				res.Gate, res.Error = nil, moved
			}
		}
		return res
	}
	if out.Err == nil && ctx.Err() == nil {
		res.Gate = s.gateAt(ctx, prep, p, rc, req, head, env)
		// The gate ran the agent's tests, which can commit: what Baton imports must be what was gated.
		if moved := movedSince(git, work, req.Branch, head); moved != "" {
			res.Gate = nil
			if res.Error == "" {
				res.Error = moved
			}
			return res
		}
	}
	if err := writeBundle(after, prep, gitEnv, work, p.bundle, req.Branch, req.StartSHA); err != nil {
		if res.Error == "" {
			res.Error = oneLine(err.Error())
		}
		return res
	}
	res.Bundle = p.bundle
	return res
}

// gate runs the project's full gate in the clone through the helper: its
// file listing and its checks run as the agent user in the run's cgroup. A
// gate that gives no answer (killed at its timeout) is one failed result.
// reportDenials is what the runner tells Baton about denied tool calls: each
// scrubbed of the run's credentials first, only then put on one line and cut
// (a token cut at the boundary would no longer match its scrub).
func reportDenials(denials []string, req dispatch.RemoteRequest) []string {
	var out []string
	for _, d := range denials {
		out = append(out, engines.ClipDenial(oneLine(scrubSecrets(d, req))))
	}
	return out
}

func (s *Server) gate(ctx context.Context, prep func(*exec.Cmd), p runPaths, in checkrun.Inputs, env []string) []gate.Result {
	req, err := json.Marshal(gateInput{Inputs: in, Env: env})
	if err != nil {
		return gateFailed(err)
	}
	var out bytes.Buffer
	if err := s.agentStep(ctx, prep, opGate, p.dir, bytes.NewReader(req), &capWriter{w: &out, max: maxGateOut}); err != nil {
		return gateFailed(err)
	}
	var results []gate.Result
	if err := json.Unmarshal(out.Bytes(), &results); err != nil {
		return gateFailed(fmt.Errorf("gate output: %w", err))
	}
	return results
}

// gateInputs are Baton's gate inputs with the run branch's tip as the runner resolved it: the gate
// scans base..tip and fails unless the clone's HEAD is that tip and clean.
func gateInputs(in checkrun.Inputs, tip string) checkrun.Inputs {
	in.Tip = tip
	return in
}

// gateAt runs the gate on the clone at head and then kills whatever the gate left running in the
// run's cgroup; the result names the commit it gated (Baton counts it only for that commit).
func (s *Server) gateAt(ctx context.Context, prep func(*exec.Cmd), p runPaths, rc *RunCgroup, req dispatch.RemoteRequest, head string, env []string) *dispatch.RemoteGate {
	gctx, cancel := context.WithTimeout(ctx, dispatch.CheckTimeout)
	defer cancel()
	g := &dispatch.RemoteGate{Tip: head, Results: s.gate(gctx, prep, p, gateInputs(req.Gate, head), s.gateEnv(env))}
	s.killRun(rc, 0)
	return g
}

// movedSince is "" when the run branch is still at head, else why the run's work is refused.
func movedSince(git func(string, ...string) (string, error), work, branch, head string) string {
	now, err := git(work, "rev-parse", "--verify", "refs/heads/"+branch)
	if err != nil || now != head {
		return fmt.Sprintf("the run branch moved during the gate (gated %s, now %q): its work is not taken", head, now)
	}
	return ""
}

// gateEnv is the agent's environment for the gate with PATH reduced to the runner's own directories
// instead of the run's bin and go/bin. That keeps the agent's own wrappers off PATH, no more: the
// gate still runs the project's tests, linters, virtualenv, npx packages and module cache, which the
// agent can change, so this gate is no security control. Secrets and TLS are scanned by Baton on its
// own copy of the imported commit (gate.SecurityScan).
func (s *Server) gateEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			kv = "PATH=" + s.path()
		}
		out = append(out, kv)
	}
	return out
}

func gateFailed(err error) []gate.Result {
	return []gate.Result{{Check: "gate", Blocking: true, Output: oneLine(err.Error())}}
}

// collect keeps what the runner needs from a finished run before its dir
// goes: the session logs (to logs/<run>/claude and codex) and Codex's last
// message, read through the helper as the agent user. The run's Codex login
// is never read back: whatever an agent left there is untrusted.
func (s *Server) collect(ctx context.Context, prep func(*exec.Cmd), req dispatch.RemoteRequest, p runPaths, res *dispatch.RemoteResult) {
	ctx, cancel := context.WithTimeout(ctx, helperTimeout)
	defer cancel()
	pr, pw := io.Pipe()
	got := make(chan exported, 1)
	go func() {
		var x exported
		var err error
		// importExport parses what an agent wrote: a panic on odd input must not kill the runner,
		// and got must always be sent or collect waits for ever.
		if safego.Do("runner session log import", func() { x, err = importExport(pr, p.logs) }) {
			err = errors.New("session log import panicked")
		}
		if err != nil {
			s.log().Warn("runner: session logs", "run", req.RunID, "err", err)
		}
		_ = pr.CloseWithError(errors.Join(err, errors.New("export refused")))
		got <- x
	}()
	err := s.agentStep(ctx, prep, opExport, p.dir, nil, pw)
	_ = pw.CloseWithError(err)
	x := <-got
	if err != nil {
		s.log().Warn("runner: export", "run", req.RunID, "err", err)
	}
	if req.Tool == dispatch.ToolCodex && len(x.summary) > 0 {
		// The agent wrote it: it may echo the run's credentials, like any of its output.
		summary := scrubSecrets(string(x.summary), req)
		res.Summary = strings.TrimSpace(summary)
		if err := writeNew(filepath.Join(p.logs, "summary.md"), []byte(summary), 0o640); err != nil && !errors.Is(err, fs.ErrExist) {
			s.log().Warn("runner: summary", "run", req.RunID, "err", err)
		}
	}
}

// runGit runs git for the runner (clone, branch, bundle) as the agent user
// in the run's cgroup (prep): hooks and fsmonitor off whatever the
// (agent-writable) clone configures, env as given. Like dispatch.Git it
// runs to its end even when ctx is cancelled (a cancelled run is still
// bundled), bounded by dispatch.GitTimeout.
func runGit(ctx context.Context, prep func(*exec.Cmd), env []string, dir string, args ...string) (string, error) {
	var out bytes.Buffer
	err := runGitTo(ctx, prep, env, dir, &out, args...)
	return strings.TrimSpace(out.String()), err
}

func runGitTo(ctx context.Context, prep func(*exec.Cmd), env []string, dir string, stdout io.Writer, args ...string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dispatch.GitTimeout)
	defer cancel()
	full := append([]string{"-C", dir, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = "/"
	cmd.Env = gitenv.Clean(env)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	if prep != nil {
		prep(cmd)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	cmd.Stdout = stdout
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// maxBundle bounds a bundle the runner writes (Baton imports at most as
// much).
const maxBundle = 512 << 20

// writeBundle bundles the run branch (its commits after start) to dst: git
// (as the agent user) writes it to stdout, the runner writes the file, mode
// 0640 so Baton (group) can read it.
func writeBundle(ctx context.Context, prep func(*exec.Cmd), env []string, work, dst, branch, start string) error {
	tmp := dst + ".tmp"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o640)
	if err != nil {
		return fmt.Errorf("bundle: %w", err)
	}
	err = runGitTo(ctx, prep, env, work, &capWriter{w: f, max: maxBundle}, "bundle", "create", "-q", "-", "refs/heads/"+branch, "^"+start)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o640)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("bundle: %w", err)
	}
	return os.Rename(tmp, dst)
}

// removeRunDir removes a run's dir and logs (and returns) what it could
// not: a run dir left behind keeps the clone and a copy of the Codex login.
// What is in it is the agent user's (removed through the helper); the dir
// is the runner's.
func (s *Server) removeRunDir(ctx context.Context, prep func(*exec.Cmd), dir string) error {
	ctx, cancel := context.WithTimeout(ctx, helperTimeout)
	defer cancel()
	err := s.agentStep(ctx, prep, opClean, dir, nil, nil)
	if rerr := os.Remove(dir); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
		err = errors.Join(err, rerr)
	}
	if err != nil {
		s.log().Error("runner: run dir left behind", "dir", dir, "err", err)
	}
	return err
}

// removeTree removes dir after making every directory in it writable for
// its owner: Go's module cache (and anything an agent chmods) has 0555
// directories whose entries RemoveAll cannot unlink. Links are never
// followed (WalkDir reports a link as a link, and only directories are
// changed); no process of the run is alive when it runs.
func removeTree(dir string) error {
	var errs []error
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil // RemoveAll reports what stays
		}
		fi, err := os.Lstat(p)
		if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o700 == 0o700 {
			return nil
		}
		if err := os.Chmod(p, fi.Mode().Perm()|0o700); err != nil {
			errs = append(errs, err)
		}
		return nil
	})
	if err := os.RemoveAll(dir); err != nil {
		return errors.Join(append(errs, err)...)
	}
	return nil
}

// release deletes a run's bundle after Baton imported it.
func (s *Server) release(id string) error {
	if !validRunID(id) {
		return errors.New("bad run id")
	}
	if err := os.Remove(s.paths(id).bundle); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// killRun kills the agent's process group (pgid > 0) and everything else
// in the run's cgroup: what the agent started in its own session, with
// another environment or elsewhere on disk is in there too.
func (s *Server) killRun(rc *RunCgroup, pgid int) {
	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	if rc != nil {
		if err := s.Cgroups.Kill(rc.Dir); err != nil {
			s.log().Warn("runner: kill run", "err", err)
		}
	}
}

// passEnv are the runner's variables an agent may see; everything else
// (Baton's, credentials, tokens) stays out.
var passEnv = []string{"LANG", "LC_ALL", "LC_CTYPE", "TZ"}

func (s *Server) path() string {
	if s.Path != "" {
		return s.Path
	}
	return os.Getenv("PATH")
}

// runEnv is a run's environment without secrets: HOME, TMPDIR and the Go
// dirs inside the run dir (Go's user config file off, so nothing a former
// run wrote steers this one; -modcacherw so the module cache is not made
// read-only and the run dir can go), the run's go/bin last on PATH, the
// user and locale. The Claude token is added by the Claude runner only. With an egress proxy in
// the request, the proxy variables point the agent's network tools (and the gate's) at it.
func (s *Server) runEnv(p runPaths, req dispatch.RemoteRequest) []string {
	env := []string{"PATH=" + s.path() + ":" + filepath.Join(p.dir, "go", "bin") + ":" + filepath.Join(p.dir, "bin"), "HOME=" + p.home, "SHELL=/bin/sh",
		"TMPDIR=" + p.tmp, "GOENV=off", "GOFLAGS=-modcacherw", "GOPATH=" + filepath.Join(p.dir, "go"),
		"GOCACHE=" + filepath.Join(p.dir, "cache", "go-build"), "XDG_CACHE_HOME=" + filepath.Join(p.dir, "cache")}
	if dir := gomodcache.Dir(s.ReposDir); dir != "" {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			env = append(env, "GOPROXY="+gomodcache.AgentProxy(dir))
		}
	}
	if req.EgressProxy != "" {
		env = append(env, egress.ProxyEnv(req.EgressProxy)...)
	}
	env = append(env, dispatch.NoTelemetryEnv...)
	return gitenv.Clean(append(env, s.userEnv()...))
}

// gitEnv is the environment of the runner's own git calls and the helper:
// the root-owned global config, no system config, HOME not writable by
// agents, hooks and fsmonitor off.
func (s *Server) gitEnv() []string {
	env := append([]string{"PATH=" + s.path()}, gitSafetyEnv(s.GitConfig, s.gitHome())...)
	return append(env, s.userEnv()...)
}

func (s *Server) gitHome() string {
	if s.GitConfig == "" {
		return "/nonexistent"
	}
	return filepath.Dir(s.GitConfig)
}

// gitSafetyEnv makes git ignore everything an agent can write but the
// repository it works in, and the repository's hooks and fsmonitor (the
// GIT_CONFIG_* entries outrank a clone's .git/config).
func gitSafetyEnv(gitConfig, home string) []string {
	if gitConfig == "" {
		gitConfig = os.DevNull
	}
	return []string{"HOME=" + home, "GIT_CONFIG_GLOBAL=" + gitConfig, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=core.fsmonitor", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=core.hooksPath", "GIT_CONFIG_VALUE_1=" + os.DevNull}
}

// HardenProcessEnv sets gitSafetyEnv in this process's own environment, for
// the git the runner starts without an explicit environment (the gate's
// file listing in a clone). XDG_CONFIG_HOME and repository-local git
// variables are removed. Call it once at start, before serving.
func HardenProcessEnv(gitConfig string) error {
	home := "/nonexistent"
	if gitConfig != "" {
		home = filepath.Dir(gitConfig)
	}
	keep := gitenv.Environ()
	drop := []string{"XDG_CONFIG_HOME"}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(keep, kv) || strings.HasPrefix(k, "GIT_CONFIG_") {
			drop = append(drop, k)
		}
	}
	for _, k := range drop {
		if err := os.Unsetenv(k); err != nil {
			return err
		}
	}
	for _, kv := range gitSafetyEnv(gitConfig, home) {
		k, v, _ := strings.Cut(kv, "=")
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	return nil
}

// replaceFile replaces p with b atomically: a new temp file in p's
// directory, synced, renamed over p (a link at p is replaced, not
// followed), directory synced.
func replaceFile(p string, b []byte, mode os.FileMode) error {
	dir := filepath.Dir(p)
	f, err := os.CreateTemp(dir, "."+filepath.Base(p)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		return err
	}
	ok = true
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// userEnv is USER and LOGNAME of the processes of a run (the agent user)
// and the locale.
func (s *Server) userEnv() []string {
	var env []string
	name := ""
	if s.Agent != nil {
		name = s.Agent.Name
	} else if u, err := user.Current(); err == nil {
		name = u.Username
	}
	if name != "" {
		env = append(env, "USER="+name, "LOGNAME="+name)
	}
	return append(env, localeEnv()...)
}

// readCodexAuth reads the stored Codex login (the runner's own file):
// opened without following a link, a regular file of at most 64 KiB.
func readCodexAuth(src string) ([]byte, error) {
	missing := func(err error) error {
		return fmt.Errorf("codex login %s unusable (%w); log in for the runner (deploy/README.md, Agent isolation, Codex login)", src, err)
	}
	f, err := openRegular(src)
	if err != nil {
		return nil, missing(err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxCodexAuth+1))
	if err == nil && (len(b) > maxCodexAuth || len(b) == 0) {
		err = errors.New("empty or larger than 64 KiB")
	}
	if err != nil {
		return nil, missing(err)
	}
	return b, nil
}

// shareLogs makes a run's logs readable for Baton (group): directories
// 0750, regular files 0640. Links and other files are left alone.
func shareLogs(dir string) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
		case d.IsDir():
			_ = os.Chmod(p, 0o750)
		case d.Type().IsRegular():
			_ = os.Chmod(p, 0o640)
		}
		return nil
	})
}

func binOr(bin, def string) string {
	if bin == "" {
		return def
	}
	return bin
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 500 {
		s = s[:500]
	}
	return s
}
