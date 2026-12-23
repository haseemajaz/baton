package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"baton/internal/checkrun"
	"baton/internal/config"
	"baton/internal/engines"
	"baton/internal/events"
	"baton/internal/gate"
	"baton/internal/projects"
)

// Error kinds in RemoteResult.ErrKind.
const (
	ErrKindTimeout  = "timeout"
	ErrKindCanceled = "canceled"
)

// RemoteRequest is one run for `baton runner` (server role). It is the wire
// format: JSON over the runner's unix socket.
type RemoteRequest struct {
	RunID string `json:"run_id"`
	// Project is the project's name (logs only).
	Project string `json:"project"`
	// Repo is Baton's clone of the project; the runner clones it read-only.
	Repo string `json:"repo"`
	// Branch is created (or continued) at StartSHA in the runner's clone.
	Branch   string `json:"branch"`
	StartSHA string `json:"start_sha"`
	Tool     string `json:"tool"`
	Model    string `json:"model,omitempty"`
	Prompt   string `json:"prompt"`
	// SessionID is the Claude session id (empty for Codex).
	SessionID  string  `json:"session_id,omitempty"`
	CapUSD     float64 `json:"cap_usd"`
	TimeoutSec int64   `json:"timeout_sec"`
	// ClaudeToken is the Claude token of a Claude run without a profile.
	ClaudeToken string `json:"claude_token,omitempty"`
	// Profile is the provider profile of a Claude run ("" = none).
	Profile string `json:"profile,omitempty"`
	// EngineEnv are the variables of the run's engine/profile from its own
	// connector (one connector's secret at most). The runner accepts only
	// names engines.AllowedEnv allows for Tool and Profile. A runner from
	// before engines refuses any Tool but claude and codex.
	EngineEnv []string `json:"engine_env,omitempty"`
	// Price is the model's price from Baton's table, for the runner's cost
	// watchdog (nil = none known; the engine's reported cost alone counts).
	Price *engines.Price `json:"price,omitempty"`
	// AuthorName and AuthorEmail are the commit identity of the run (the repo's, else [git] in the config; gitident.Resolve).
	AuthorName  string `json:"author_name,omitempty"`
	AuthorEmail string `json:"author_email,omitempty"`
	// Gate is the project's gate policy and baselines from Baton's state.
	Gate checkrun.Inputs `json:"gate"`
	// ReportOnly (a routine run): the runner runs no gate and writes no bundle; only the agent's
	// summary and cost come back.
	ReportOnly bool `json:"report_only,omitempty"`
	// NoTools (the autopilot's review agent): Claude starts with no tools at all.
	NoTools bool `json:"no_tools,omitempty"`
	// EgressProxy is the allowlisting proxy the agent's network tools must use (an http URL on
	// loopback, with credentials for a run that may use the web); the runner puts it in HTTPS_PROXY
	// and HTTP_PROXY. DenyWeb withholds WebFetch and WebSearch from a Claude run. Both come with the
	// "egress" runner feature; Baton refuses to start a run on a runner without it when egress is on.
	EgressProxy string `json:"egress_proxy,omitempty"`
	DenyWeb     bool   `json:"deny_web,omitempty"`
	// AgentToolsURL, AgentToolsToken and AgentTools are the run's grant of Baton's agent tools (T-74,
	// runner feature "agent-tools"): the loopback MCP endpoint, the run's bearer token (the runner puts
	// it only in the agent's environment) and the tool names.
	AgentToolsURL   string   `json:"agent_tools_url,omitempty"`
	AgentToolsToken string   `json:"agent_tools_token,omitempty"`
	AgentTools      []string `json:"agent_tools,omitempty"`
}

// Timeout is the agent timeout (0 = none).
func (r RemoteRequest) Timeout() time.Duration { return time.Duration(r.TimeoutSec) * time.Second }

// RemoteGate is the gate the runner ran in its sandbox after the agent.
type RemoteGate struct {
	Results []gate.Result `json:"results"`
	// Tip is the commit the runner gated; Baton counts the gate only when it is the commit it imported.
	Tip string `json:"tip"`
}

// RemoteResult is the runner's answer to a RemoteRequest.
type RemoteResult struct {
	USD     float64 `json:"usd"`
	Summary string  `json:"summary"`
	// Error is non-empty when the agent did not finish normally; ErrKind
	// tells a timeout or a cancel apart.
	Error   string `json:"error,omitempty"`
	ErrKind string `json:"err_kind,omitempty"`
	// Gate is nil when the gate did not run (agent error, no commit).
	Gate *RemoteGate `json:"gate,omitempty"`
	// Bundle is <agent home>/out/<run>.bundle with the run branch, empty
	// when the branch has no new commit.
	Bundle string `json:"bundle,omitempty"`
	LogDir string `json:"log_dir"`
	// Usage is what the engine reported (new engines and profiles); absent
	// from runners before engines.
	Usage *engines.Usage `json:"usage,omitempty"`
	// Denials are the tool calls the engine refused for lack of permission
	// (at most engines.MaxDenials); absent from runners before this field.
	Denials []string `json:"denials,omitempty"`
	// NoTools confirms the run started with no tools (RemoteRequest.NoTools); a runner from before
	// it never sets it, and Baton then discards the answer.
	NoTools bool `json:"no_tools,omitempty"`
}

// Remote runs agents outside Baton: the server role's `baton runner` as
// user baton-agent. Run returns an error only when the runner could not be
// asked or answer (the run then counts as interrupted).
type Remote interface {
	Run(ctx context.Context, req RemoteRequest) (RemoteResult, error)
	// Alive lists the run ids the runner is executing.
	Alive(ctx context.Context) ([]string, error)
	// Cancel kills a run the runner is executing.
	Cancel(ctx context.Context, runID string) error
	// Release deletes a run's bundle once Baton imported it.
	Release(ctx context.Context, runID string) error
}

// FeatureRemote is a Remote that can say what it supports (runner.Features). Baton sends a run only
// the runner has said it can do; a Remote without it supports nothing optional.
type FeatureRemote interface {
	Features(ctx context.Context) ([]string, error)
}

// FeatureNoTools is the runner feature "a run with no tools" (runner.Features).
const FeatureNoTools = "no-tools"

// FeatureEgress is the runner feature "puts the egress proxy into the agent's environment and
// withholds the web tools" (runner.Features).
const FeatureEgress = "egress"

// remoteSupports reports whether the remote says it has feature.
func remoteSupports(ctx context.Context, r Remote, feature string) bool {
	fr, ok := r.(FeatureRemote)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	feats, err := fr.Features(ctx)
	return err == nil && slices.Contains(feats, feature)
}

// AgentPath reports whether path lies in the agent home's work dir (server
// role): a remote run's clone, where Baton never runs git.
func AgentPath(cfg config.Config, path string) bool {
	if cfg.Role != config.RoleServer || cfg.Server.AgentHome == "" || path == "" {
		return false
	}
	work := filepath.Join(cfg.Server.AgentHome, "work") + string(filepath.Separator)
	return strings.HasPrefix(filepath.Clean(path)+string(filepath.Separator), work)
}

// remoteOutcome is what a remote run left for finish besides RunResult.
type remoteOutcome struct {
	gate      *RemoteGate
	importErr error
}

// callRemote sends req to the runner and maps its answer to a RunResult. called is false when the
// run never reached the runner (no Claude token): res.Err says why. rerr is the runner call's own error.
func (d *Dispatcher) callRemote(ctx context.Context, req RemoteRequest) (res RunResult, out RemoteResult, rerr error, called bool) {
	if req.Tool == ToolClaude && req.Profile == "" && d.Token != nil {
		tok, err := d.Token()
		if err == nil && tok == "" {
			err = errors.New("empty")
		}
		if err != nil {
			res.Err = fmt.Errorf("claude token (credential claude-token; set it with `baton connector set claude`): %w", err)
			return res, RemoteResult{}, nil, false
		}
		req.ClaudeToken = tok
	}
	d.fillGoModules(ctx, req)
	req, release, eerr := d.withEgress(ctx, req)
	defer release()
	if eerr != nil {
		res.Err = eerr
		return res, RemoteResult{}, nil, false
	}
	req, releaseTools := d.withAgentTools(ctx, req)
	defer releaseTools()
	out, err := d.Remote.Run(ctx, req)
	res.USD, res.Summary, res.Usage, res.Denials = out.USD, out.Summary, out.Usage, out.Denials
	switch {
	case err != nil && ctx.Err() != nil:
		res.Err = fmt.Errorf("runner: %w", ctx.Err())
	case err != nil:
		res.Err = fmt.Errorf("runner: %w", err)
	case out.ErrKind == ErrKindTimeout:
		res.Err = fmt.Errorf("%s: %w", out.Error, context.DeadlineExceeded)
	case out.ErrKind == ErrKindCanceled:
		res.Err = fmt.Errorf("%s: %w", out.Error, context.Canceled)
	case out.Error != "":
		res.Err = errors.New(out.Error)
	}
	return res, out, err, true
}

// fillGoModules downloads the Go modules of the run's base commit into the cache agents read, since
// they cannot reach every host modules come from. The base, never the run branch: what an agent wrote
// there names nothing Baton fetches. A failure is logged; the run starts either way.
func (d *Dispatcher) fillGoModules(ctx context.Context, req RemoteRequest) {
	base := req.Gate.Base
	if base == "" && req.ReportOnly {
		base = req.StartSHA // a routine run starts at its base branch
	}
	if d.GoModules == nil || req.NoTools || base == "" {
		return
	}
	if n, err := d.GoModules.Fill(ctx, req.Repo, base); err != nil {
		slog.Warn("dispatch: Go modules not all fetched for the agent", "run", req.RunID, "modules", n, "err", err)
	}
}

// runRemote sends the run to the runner, imports its bundle and finishes
// the run as an in-process run would.
func (d *Dispatcher) runRemote(ctx context.Context, r live, req RemoteRequest, title string) {
	res, out, err, called := d.callRemote(ctx, req)
	if !called {
		d.finish(r, res, title)
		return
	}
	r.remote = &remoteOutcome{gate: out.Gate}
	bg := context.WithoutCancel(ctx)
	want := filepath.Join(d.Cfg.Server.AgentHome, "out", r.ID+".bundle")
	if out.Bundle == "" && err != nil && ctx.Err() != nil {
		// Cancelled: the runner bundles the branch once the agent has
		// died, after Run returned. Import it now, not at the next restart.
		out.Bundle = d.awaitCancelledBundle(bg, r.ID, want)
	}
	if out.Bundle != "" {
		if filepath.Clean(out.Bundle) != want {
			r.remote.importErr = fmt.Errorf("bundle import: unexpected path %s (want %s)", out.Bundle, want)
		} else if _, err := ImportBundle(bg, r.env, r.root, want, r.Branch, r.startSHA, r.ID); err != nil {
			r.remote.importErr = err
		}
		if err := d.Remote.Release(bg, r.ID); err != nil {
			slog.Warn("dispatch: runner release", "run", r.ID, "err", err)
		}
	}
	if r.remote.importErr != nil {
		slog.Warn("dispatch: bundle refused", "run", r.ID, "err", r.remote.importErr)
	}
	if r.remote.gate != nil && len(r.remote.gate.Results) > 0 {
		checkrun.Record(d.DB, r.ProjectID, gate.ModeFull, r.remote.gate.Results)
	}
	d.finish(r, res, title)
}

// Defaults of the wait for a cancelled run's bundle.
const (
	cancelPollEvery = 500 * time.Millisecond
	cancelPollMax   = 2 * time.Minute
)

// awaitCancelledBundle waits (bounded) until the runner no longer executes
// the cancelled run id, then returns the path of its bundle if the runner
// left a regular file there, else "". ctx must not be the run's cancelled
// context. When the wait gives up, salvageBundles imports the bundle at the
// next restart.
func (d *Dispatcher) awaitCancelledBundle(ctx context.Context, id, bundle string) string {
	every, limit := d.CancelPollEvery, d.CancelPollMax
	if every <= 0 {
		every = cancelPollEvery
	}
	if limit <= 0 {
		limit = cancelPollMax
	}
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		ids, err := d.Remote.Alive(qctx)
		cancel()
		if err != nil || !slices.Contains(ids, id) {
			// Done, or the runner is gone (restarted, stopped): an unreachable
			// runner runs nothing, and it writes a bundle whole (temp file,
			// then rename), so what is there is final. Waiting on would only
			// hold up Baton's own shutdown.
			if err != nil {
				slog.Warn("dispatch: runner unreachable after a cancel; importing what it left", "run", id, "err", err)
			}
			break
		}
		select {
		case <-deadline.C:
			slog.Warn("dispatch: cancelled run still alive in the runner; its bundle is imported at the next restart", "run", id)
			return ""
		case <-ctx.Done():
			return ""
		case <-tick.C:
		}
	}
	if fi, err := os.Lstat(bundle); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	return bundle
}

// aliveRuns asks the runner which runs it executes; nil when there is no
// runner. An unreachable runner runs nothing (its agents die with it).
func (d *Dispatcher) aliveRuns() func() map[string]bool {
	if d.Remote == nil {
		return nil
	}
	var set map[string]bool
	return func() map[string]bool {
		if set != nil {
			return set
		}
		set = map[string]bool{}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ids, err := d.Remote.Alive(ctx)
		if err != nil {
			slog.Warn("dispatch: runner alive query failed; its runs count as gone", "err", err)
			ids = nil
		}
		for _, id := range ids {
			set[id] = true
		}
		return set
	}
}

// cancelRemote asks the runner to kill a run (recovery past the deadline).
func (d *Dispatcher) cancelRemote(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := d.Remote.Cancel(ctx, id); err != nil {
		slog.Warn("dispatch: runner cancel", "run", id, "err", err)
	}
}

// salvageBundles imports the bundles the runner left in <agent home>/out for
// runs that ended as interrupted or stopped by the owner: the runner bundles a branch with
// commits even when its run was cancelled or Baton hung up, and Baton may
// have been down when it ended. Each bundle is imported (ImportBundle checks
// it as after a normal run) and released once; the run's reason says how it
// went, so a later recovery skips it. Bundles of other runs stay.
func (d *Dispatcher) salvageBundles() {
	out := filepath.Join(d.Cfg.Server.AgentHome, "out")
	ents, err := os.ReadDir(out)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("dispatch: runner bundles", "err", err)
		}
		return
	}
	for _, e := range ents {
		id, ok := strings.CutSuffix(e.Name(), ".bundle")
		if !ok || d.owns(id) {
			continue
		}
		r, err := getRunByID(d.DB, id)
		if err != nil || r.State != StateFailed || (r.Reason != ReasonInterrupted && r.Reason != ReasonStopped) || !AgentPath(d.Cfg, r.Worktree) {
			continue
		}
		if IsRoutineItem(r.ItemID) {
			// A routine run's work is its report: its branch is never imported, only released.
			ctx, cancel := context.WithTimeout(context.Background(), GitTimeout)
			_, _ = d.DB.Exec(`UPDATE runs SET reason = ? WHERE id = ? AND reason = ?`, r.Reason+"; routine run, bundle discarded", id, r.Reason)
			if err := d.Remote.Release(ctx, id); err != nil {
				slog.Warn("dispatch: runner release", "run", id, "err", err)
			}
			cancel()
			continue
		}
		var start string
		_ = d.DB.QueryRow(`SELECT start_sha FROM runs WHERE id = ?`, id).Scan(&start)
		p, err := projects.Get(d.DB, r.ProjectID)
		if err != nil || start == "" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), GitTimeout)
		reason := r.Reason + "; the branch was imported from the runner's bundle"
		if _, err := ImportBundle(ctx, nil, p.Path, filepath.Join(out, e.Name()), r.Branch, start, id); err != nil {
			reason = r.Reason + "; " + oneLine(err.Error(), 300)
			slog.Warn("dispatch: bundle of an interrupted run refused", "run", id, "err", err)
		} else {
			_ = events.Record(d.DB, "run_salvaged", r.ProjectID, fmt.Sprintf("%s: branch %s imported from the bundle of interrupted run %s", r.ItemID, r.Branch, id))
		}
		_, _ = d.DB.Exec(`UPDATE runs SET reason = ? WHERE id = ? AND reason = ?`, reason, id, r.Reason)
		if err := d.Remote.Release(ctx, id); err != nil {
			slog.Warn("dispatch: runner release", "run", id, "err", err)
		}
		cancel()
	}
}
