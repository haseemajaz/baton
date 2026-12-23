package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/gitident"
	"baton/internal/projects"
	"baton/internal/routing"
	"baton/internal/settings"
)

// StateDone ends a routine run that finished (a task run ends in review, merged or failed).
const StateDone = "done"

// RoutineItemPrefix starts the item id of a routine run (R-<routine id>): such a run has no
// backlog item, so recovery and review leave BACKLOG.md alone for it.
const RoutineItemPrefix = "R-"

// IsRoutineItem reports whether item id belongs to a routine run.
func IsRoutineItem(id string) bool { return strings.HasPrefix(id, RoutineItemPrefix) }

// validRoutineItemID accepts R-<letters, digits, "-", "_", ".">: the id is part of a path and a branch name.
func validRoutineItemID(id string) bool {
	if !IsRoutineItem(id) || len(id) > 80 {
		return false
	}
	for _, r := range id {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' && r != '.' {
			return false
		}
	}
	return true
}

// RoutineSummaryMax bounds the text a routine run returns (the final message of the agent).
const RoutineSummaryMax = 20000

// LessonsItemPrefix starts the item id of a run that reads a finished run (internal/lessons).
const LessonsItemPrefix = RoutineItemPrefix + "lessons-"

// Refusals of RunRoutine that are not failures: the routine layer records or retries them.
var (
	// ErrBusy: no agent slot is free now (concurrency or per-project cap).
	ErrBusy = errors.New("no free agent slot")
	// ErrNotNow: the dispatcher may not start an agent now (off, paused, a plan limit, the budget).
	ErrNotNow = errors.New("the dispatcher may not start an agent now")
)

// RoutineJob is one agent run that belongs to a routine, not to a backlog item. The routine layer
// writes the prompt; the agent works on a throw-away copy of the project and nothing it commits is
// ever imported, pushed or merged.
type RoutineJob struct {
	RoutineID int64
	// ItemID, when set, is the run's item id instead of R-<RoutineID> (the autopilot's review runs:
	// R-review-<item>); it must start with RoutineItemPrefix and holds only letters, digits and "-_.".
	ItemID    string
	ProjectID string
	// Name is the routine's name (events, branch name of the throw-away copy).
	Name string
	// Size picks the engine route and the default cap; Model (optional) overrides a plain Claude run.
	Size, Model string
	// CapUSD is the run's cap (0 = the size's cap from the spending limits).
	CapUSD float64
	Prompt string
	// NoTools runs the agent with no tools at all (Claude only: another engine is refused with
	// ErrNotNow). A run that only reads the text it is given needs none, and one that reads
	// untrusted text (a diff) must have none.
	NoTools bool
	// NoProfile keeps the run off provider profiles (DeepSeek, OpenRouter): its prompt may hold vault
	// text or the diff of a risky item. Only plain Claude targets of the size's route are used, and
	// with none ready it is ErrNotNow.
	NoProfile bool
	// Admitted, when set, is called once the run row exists and the agent is about to start (the
	// dispatcher accepted the job); it is not called when RunRoutine refuses.
	Admitted func()
}

// RoutineResult is what a finished routine run left.
type RoutineResult struct {
	Run Run
	// Text is the agent's final message (at most RoutineSummaryMax bytes), "" when it gave none.
	Text string
	// Infra, when set, is why the platform (not the task) failed the run: it may be tried again.
	Infra string
}

// RunRoutine runs the job's agent to its end and returns the closed run row. It reuses the task
// run machinery: routing and budget (Dispatcher.route), the runs table (so the spend, the reserved
// cap and recovery count it), the runner service in the server role (callRemote) or an in-process
// agent in a detached worktree, and the usage accounting. Unlike a task run it has no item, no
// branch, no gate and no import: the copy is discarded when the run ends.
//
// ErrBusy and ErrNotNow (wrapped, with the reason) mean nothing was started.
func (d *Dispatcher) RunRoutine(ctx context.Context, job RoutineJob) (RoutineResult, error) {
	if job.NoTools && d.Remote != nil && !remoteSupports(ctx, d.Remote, FeatureNoTools) {
		return RoutineResult{}, errors.New("dispatch: the runner does not offer runs without tools (update baton on the server); nothing was started")
	}
	l, spec, req, err := d.startRoutineLocked(ctx, job)
	if err != nil {
		return RoutineResult{}, err
	}
	defer d.wg.Done()
	defer d.active.Delete(l.ID)
	ctx, cancel := context.WithCancel(ctx)
	d.cancels.Store(l.ID, cancel)
	defer d.cancels.Delete(l.ID)
	defer cancel()
	if job.Admitted != nil {
		job.Admitted()
	}
	var res RunResult
	if d.Remote != nil {
		var out RemoteResult
		var called bool
		res, out, _, called = d.callRemote(ctx, req)
		if job.NoTools && called && res.Err == nil && !out.NoTools {
			// an answer that is not confirmed to come from a run without tools is not used
			res.Err, res.Summary = errors.New("the runner did not confirm a run without tools"), ""
		}
		if called && out.Bundle != "" {
			// The agent committed something: a routine never imports it.
			if err := d.Remote.Release(context.WithoutCancel(ctx), l.ID); err != nil {
				d.logWarn("routine bundle release", l.ID, err)
			}
		}
	} else {
		res = d.runner(l.Tool).Run(ctx, spec)
		d.removeRoutineWorktree(l)
	}
	return d.finishRoutine(l, res), nil
}

// startRoutineLocked is startRoutine under d.mu, released by defer: a panic inside it (a bad
// row, an engine adapter) must not leave the dispatcher's start lock held for ever.
func (d *Dispatcher) startRoutineLocked(ctx context.Context, job RoutineJob) (live, RunSpec, RemoteRequest, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.startRoutine(ctx, job)
}

// startRoutine checks the dispatcher's limits, inserts the run row and prepares the copy the agent
// works in. It runs with d.mu held and, on success, has taken the run's wg and active slots.
func (d *Dispatcher) startRoutine(ctx context.Context, job RoutineJob) (live, RunSpec, RemoteRequest, error) {
	now := d.now()
	p, err := projects.Get(d.DB, job.ProjectID)
	if err != nil {
		return live{}, RunSpec{}, RemoteRequest{}, err
	}
	if p.Track != projects.TrackTracked || !p.Git {
		return live{}, RunSpec{}, RemoteRequest{}, fmt.Errorf("dispatch: %s is not a tracked git project", p.Name)
	}
	if why := d.skip(p.ID); why != "" {
		return live{}, RunSpec{}, RemoteRequest{}, fmt.Errorf("dispatch: %s is not run here: %s", p.Name, why)
	}
	switch {
	case !d.Cfg.Dispatch.Enabled:
		return live{}, RunSpec{}, RemoteRequest{}, fmt.Errorf("%w: %s", ErrNotNow, ReasonDisabled)
	case settings.Bool(d.DB, settings.KeyDispatchPaused, false):
		return live{}, RunSpec{}, RemoteRequest{}, fmt.Errorf("%w: %s", ErrNotNow, ReasonPaused)
	case d.automaticOff():
		return live{}, RunSpec{}, RemoteRequest{}, fmt.Errorf("%w: %s", ErrNotNow, ReasonAutopilotOff)
	}
	// A deploy's drain and the global circuit breaker stop routines and the autopilot's reviews too.
	if why := d.automaticBlocked(ctx); why != "" {
		return live{}, RunSpec{}, RemoteRequest{}, fmt.Errorf("%w: %s", ErrNotNow, why)
	}
	// A routine is a read-only run, but it is an agent process like any: it waits for the host's
	// memory and disk the same way (Run now included).
	low, unavailable := d.checkResources()
	d.noteResources(low, unavailable)
	if low != "" {
		return live{}, RunSpec{}, RemoteRequest{}, fmt.Errorf("%w: %s", ErrNotNow, low)
	}
	running, err := listRuns(d.DB, `WHERE state = ?`, StateRunning)
	if err != nil {
		return live{}, RunSpec{}, RemoteRequest{}, err
	}
	perProject := 0
	for _, r := range running {
		if r.ProjectID == p.ID {
			perProject++
		}
	}
	if len(running) >= d.Cfg.Dispatch.Concurrency || perProject >= d.Cfg.Dispatch.PerProject {
		return live{}, RunSpec{}, RemoteRequest{}, ErrBusy
	}

	size := job.Size
	if size == "" {
		size = "m"
	}
	itemID := fmt.Sprintf("%s%d", RoutineItemPrefix, job.RoutineID)
	if job.ItemID != "" {
		if !validRoutineItemID(job.ItemID) {
			return live{}, RunSpec{}, RemoteRequest{}, fmt.Errorf("dispatch: invalid routine item id %q", job.ItemID)
		}
		itemID = job.ItemID
	}
	c := candidate(d.Cfg, p, backlog.Item{ID: itemID, Title: job.Name, Size: size})
	c.cap = job.CapUSD
	if c.cap <= 0 && job.NoTools {
		c.cap = d.Cfg.Dispatch.ReviewCapUSD // a tool-less review reads one diff and answers (T-71)
	}
	var avoid func(routing.Target) bool
	if job.NoProfile {
		avoid = func(t routing.Target) bool { return t.Profile != "" || t.Engine != ToolClaude }
	}
	c, why := d.routeAvoiding(c, now, avoid)
	if why != "" {
		return live{}, RunSpec{}, RemoteRequest{}, fmt.Errorf("%w: %s", ErrNotNow, why)
	}
	if job.NoTools && c.Tool != ToolClaude {
		return live{}, RunSpec{}, RemoteRequest{}, fmt.Errorf("%w: %s", ErrNotNow, "no engine without tools for this size (Claude is needed)")
	}
	if job.Model != "" && c.Tool == ToolClaude && c.Profile == "" {
		c.Model = job.Model
	}

	var id gitident.Identity
	if d.Remote != nil {
		if id, err = gitident.Resolve(ctx, d.Cfg.Git, p.Path); err != nil {
			return live{}, RunSpec{}, RemoteRequest{}, fmt.Errorf("dispatch: %w", err)
		}
	}
	if d.BeforeStart != nil {
		if err := d.BeforeStart(ctx, p); err != nil {
			d.logWarn("routine: sync before the run failed; starting from the local main", p.Name, err)
		}
	}
	env, err := PushGuardEnv(ctx, os.Environ(), p.Path)
	if err != nil {
		return live{}, RunSpec{}, RemoteRequest{}, err
	}
	baseBranch, err := Git(ctx, env, p.Path, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return live{}, RunSpec{}, RemoteRequest{}, fmt.Errorf("main tree has no current branch: %w", err)
	}
	if d.BaseGuard != nil {
		if err := d.BaseGuard(p, baseBranch); err != nil {
			return live{}, RunSpec{}, RemoteRequest{}, fmt.Errorf("dispatch: %w", err)
		}
	}
	baseSHA, err := Git(ctx, env, p.Path, "rev-parse", "HEAD")
	if err != nil {
		return live{}, RunSpec{}, RemoteRequest{}, err
	}

	l := live{proj: p, root: p.Path, env: env, startSHA: baseSHA, ctx: ctx}
	l.ID = newRunID(now)
	l.ProjectID, l.ItemID, l.Tool, l.Model, l.Size = p.ID, itemID, c.Tool, c.Model, size
	l.BaseBranch, l.State, l.Started, l.CapUSD = baseBranch, StateRunning, now, d.runCap(Limits(d.DB, d.Cfg), c)
	l.Profile, l.Route = c.Profile, c.Route
	if c.Tool == ToolClaude {
		l.Session = newUUID()
	}
	l.Branch = fmt.Sprintf("baton/routine-%d-%s", job.RoutineID, l.ID[len("r-"):])
	remote := d.Remote != nil
	if remote {
		l.Worktree = filepath.Join(d.Cfg.Server.AgentHome, "work", l.ID, "repo")
		l.logDir = filepath.Join(d.Cfg.Server.AgentHome, "logs", l.ID)
	} else {
		l.Worktree = filepath.Join(worktreesDir(d.Cfg), p.ID, itemID+"-"+l.ID[len("r-"):])
		l.logDir = filepath.Join(d.Cfg.DataDir, "runs", l.ID)
	}
	if err := insertRun(d.DB, l.Run); err != nil {
		return live{}, RunSpec{}, RemoteRequest{}, err
	}
	fail := func(reason string) (live, RunSpec, RemoteRequest, error) {
		d.endRun(l.ID, StateRunning, StateFailed, reason)
		return live{}, RunSpec{}, RemoteRequest{}, fmt.Errorf("dispatch: %s", reason)
	}
	if !remote {
		if err := os.MkdirAll(filepath.Dir(l.Worktree), 0o700); err != nil {
			return fail("worktree: " + err.Error())
		}
		_, _ = Git(ctx, env, p.Path, "worktree", "prune")
		if _, err := Git(ctx, env, p.Path, "worktree", "add", "--detach", l.Worktree, baseSHA); err != nil {
			return fail("worktree: " + err.Error())
		}
		if err := os.MkdirAll(l.logDir, 0o700); err != nil {
			d.removeRoutineWorktree(l)
			return fail("run log dir: " + err.Error())
		}
	}
	if _, err := d.DB.Exec(`UPDATE runs SET worktree = ?, branch = ?, base_branch = ?, start_sha = ? WHERE id = ?`,
		l.Worktree, l.Branch, l.BaseBranch, l.startSHA, l.ID); err != nil {
		d.removeRoutineWorktree(l)
		return fail("run row: " + err.Error())
	}
	_ = events.Record(d.DB, "run_started", p.ID, fmt.Sprintf("%s %s (%s %s, run %s)%s", itemID, job.Name, engineName(l.Run), displayModel(l.Model), l.ID, routeNote(l.Route)))

	engineEnv, err := d.engineEnv(l)
	if err != nil {
		d.removeRoutineWorktree(l)
		return fail("engine credentials: " + err.Error())
	}
	prompt := job.Prompt
	if note := p.BrainNote; note != "" && d.Vault.Root != "" && !job.NoTools {
		if _, _, err := d.Vault.Status(note); err == nil {
			prompt += routineBrainLine(ctx, d, note, l.Profile, remote)
		}
	}
	spec := RunSpec{Profile: l.Profile, EngineEnv: engineEnv, Price: watchPrice(d.prices(), l.Run),
		RunID: l.ID, Tool: l.Tool, Model: l.Model, Worktree: l.Worktree, SessionID: l.Session, LogDir: l.logDir,
		CapUSD: l.CapUSD, Timeout: time.Duration(d.Cfg.Dispatch.TimeoutMin[size]) * time.Minute, Env: env, Prompt: prompt,
		OnStart: func(pid int) { _, _ = d.DB.Exec(`UPDATE runs SET pid = ? WHERE id = ?`, pid, l.ID) },
		NoTools: job.NoTools,
	}
	var req RemoteRequest
	if remote {
		req = RemoteRequest{RunID: l.ID, Project: p.Name, Repo: p.Path, Branch: l.Branch, StartSHA: l.startSHA,
			Tool: l.Tool, Model: l.Model, Prompt: prompt, SessionID: l.Session, CapUSD: l.CapUSD,
			TimeoutSec: int64(spec.Timeout / time.Second), Profile: l.Profile, EngineEnv: engineEnv, Price: spec.Price}
		req.AuthorName, req.AuthorEmail = id.Name, id.Email
		req.ReportOnly = true // the runner runs no gate and writes no bundle for a routine
		req.NoTools = job.NoTools
	}
	d.active.Store(l.ID, true)
	d.wg.Add(1)
	return l, spec, req, nil
}

// removeRoutineWorktree deletes the detached copy of an in-process routine run.
func (d *Dispatcher) removeRoutineWorktree(l live) {
	if d.Remote != nil || l.Worktree == "" {
		return
	}
	ctx := context.WithoutCancel(l.ctx)
	if _, err := Git(ctx, l.env, l.root, "worktree", "remove", "--force", l.Worktree); err != nil {
		d.logWarn("routine: worktree not removed", l.ID, err)
	}
	_, _ = Git(ctx, l.env, l.root, "worktree", "prune")
}

// removeStaleRoutineWorktree deletes the detached copy an in-process routine run left when Baton
// died during it (the runner's clones are the runner's to clean). Only a path under Baton's own
// worktrees directory is touched.
func removeStaleRoutineWorktree(cfg config.Config, repo, worktree string) {
	root := worktreesDir(cfg) + string(filepath.Separator)
	if worktree == "" || AgentPath(cfg, worktree) || !strings.HasPrefix(worktree, root) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), GitTimeout)
	defer cancel()
	if _, err := Git(ctx, os.Environ(), repo, "worktree", "remove", "--force", worktree); err != nil {
		_ = os.RemoveAll(worktree)
	}
	_, _ = Git(ctx, os.Environ(), repo, "worktree", "prune")
}

// finishRoutine closes the run row from the agent's result and returns it.
func (d *Dispatcher) finishRoutine(l live, res RunResult) RoutineResult {
	text := res.Summary
	if strings.TrimSpace(text) == "" && res.Err == nil {
		text = lastResultText(filepath.Join(l.logDir, "agent.log"))
	}
	text = clipBytes(strings.TrimSpace(text), RoutineSummaryMax)
	if res.Usage != nil {
		recordUsage(d.DB, l.Run, res.Usage)
	}
	usd := d.runUSD(l, res)
	state, reason := StateDone, ""
	if res.Err != nil {
		state, reason = StateFailed, failReason(res.Err, d.Cfg.Dispatch.TimeoutMin[l.Size])
		if d.ownerStopped(l.ID) {
			reason = ReasonInterrupted // the owner's stop, whatever error the killed agent left
		} else if k := transientKind(res.Err, res.Summary, logTail(l.logDir), false); IsInfra(k) {
			l.infra = k // the platform failed: counts toward the global breaker (not the project's streak)
			d.countFailure(l, reason)
		}
	} else {
		d.br().EngineOK()
	}
	stored := clipBytes(text, 8000)
	_, _ = d.DB.Exec(`UPDATE runs SET usd = ?, summary = ? WHERE id = ?`, usd, stored, l.ID)
	if !d.endRun(l.ID, StateRunning, state, reason) {
		superseded(l.Run)
	}
	out, err := getRunByID(d.DB, l.ID)
	if err != nil {
		out = l.Run
		out.State, out.Reason, out.USD, out.Summary = state, reason, usd, stored
	}
	return RoutineResult{Run: out, Text: text, Infra: l.infra}
}

// clipBytes cuts s to at most n bytes on a rune boundary.
func clipBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

func (d *Dispatcher) logWarn(msg, ref string, err error) {
	slog.Warn("dispatch: "+msg, "ref", ref, "err", err)
}

// routineBrainLine tells a routine run where its project's brain note is. A run in the runner has no
// brain MCP of the owner's: it reads the note's file in the vault (group-readable for baton-agent), or
// with Baton's agent tools brain_read (named in the tools section of the prompt).
func routineBrainLine(ctx context.Context, d *Dispatcher, note, profile string, remote bool) string {
	if remote {
		if !remoteBrainNote(note, profile) || !d.vaultMasked(ctx) {
			return ""
		}
		if file, err := d.Vault.File(note); err == nil {
			return fmt.Sprintf("\n\nRead the project's brain note first: %s (a file in the vault, read-only for you; never edit the vault).\n", file)
		}
		return ""
	}
	return fmt.Sprintf("\n\nRead the project's brain note first via brain_read: %s\n", note)
}
