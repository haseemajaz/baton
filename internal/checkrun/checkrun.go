// Package checkrun runs the quality gate for a repository the way the CLI,
// the pre-commit hook and the MCP server all do: policy from the state DB,
// plan, baselines, run, then gate_runs rows and a "gate" event.
package checkrun

import (
	"baton/internal/agents"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/gate"
	"baton/internal/projects"
	"baton/internal/state"
)

// LoadPolicy returns the per-project check -> blocking overrides.
func LoadPolicy(db *state.DB, projectID string) (map[string]bool, error) {
	rows, err := db.Query(`SELECT check_name, blocking FROM gate_policy WHERE project_id = ?`, projectID)
	if err != nil {
		return nil, fmt.Errorf("gate policy: %w", err)
	}
	defer func() { _ = rows.Close() }()
	m := map[string]bool{}
	for rows.Next() {
		var n string
		var b bool
		if err := rows.Scan(&n, &b); err != nil {
			return nil, err
		}
		m[n] = b
	}
	return m, rows.Err()
}

// Run runs the gate for root in mode (gate.ModeFast narrows to staged files,
// gate.ModeFull checks everything). db may be nil (state unavailable): the
// checks then run with the default policy and nothing is recorded. The
// returned project is zero when root is not a registered project. The error
// is non-nil only when the run could not start.
func Run(ctx context.Context, db *state.DB, cfg config.Config, root, mode string) ([]gate.Result, projects.Project, error) {
	return RunEnv(ctx, db, cfg, root, mode, nil)
}

// RunEnv is Run with env as the base environment of the check commands
// (nil = os.Environ()); the dispatcher passes the push guard.
func RunEnv(ctx context.Context, db *state.DB, cfg config.Config, root, mode string, env []string) ([]gate.Result, projects.Project, error) {
	return run(ctx, db, cfg, root, mode, "", "", nil, env)
}

// RunBase is RunEnv in full mode against base, the commit a run's work started from (T-69): only
// findings the work introduced block (gate.PlanBase). baseConfig is the project's .baton.toml at
// base (nil = read the worktree's, which the agent may have changed). The dispatcher's in-process
// gate uses it.
func RunBase(ctx context.Context, db *state.DB, cfg config.Config, root, base, tip string, baseConfig *string, env []string) ([]gate.Result, projects.Project, error) {
	return run(ctx, db, cfg, root, gate.ModeFull, base, tip, baseConfig, env)
}

func run(ctx context.Context, db *state.DB, cfg config.Config, root, mode, base, tip string, baseConfig *string, env []string) ([]gate.Result, projects.Project, error) {
	if mode != gate.ModeFast && mode != gate.ModeFull {
		return nil, projects.Project{}, fmt.Errorf("unknown check mode %q (fast or full)", mode)
	}
	var files []string
	if mode == gate.ModeFast {
		var err error
		if files, err = gate.StagedFiles(root); err != nil {
			return nil, projects.Project{}, err
		}
	}
	var p projects.Project
	var policy map[string]bool
	if db != nil {
		if pp, ok := projects.ForPath(db, root); ok {
			p = pp
		} else if pid, _ := agents.ResolverFor(db)(root); pid != "" {
			// A dispatcher worktree lives outside the project: use the
			// project's policy and baselines all the same.
			if pp, err := projects.Get(db, pid); err == nil {
				p = pp
			}
		}
		if p.ID != "" {
			policy, _ = LoadPolicy(db, p.ID)
		}
	}
	in := Inputs{Policy: policy, Base: base, Tip: tip, BaseConfig: baseConfig}
	if p.ID != "" && cfg.DataDir != "" {
		in.Baselines, _ = loadBaselines(baselineDir(cfg, p.ID))
	}
	results := gate.RunEnv(ctx, root, Plan(root, mode, files, in), env)
	if p.ID != "" {
		Record(db, p.ID, mode, results)
	}
	return results, p, nil
}

// Inputs are what a gate run takes from Baton's state besides the tree: the
// project's policy and its baselines. The server role sends them to the
// runner, which has no access to the state DB or the data dir.
type Inputs struct {
	// Policy maps check name -> blocking (gate_policy rows).
	Policy map[string]bool `json:"policy,omitempty"`
	// Baselines maps check name -> known findings (baselines/<project>/<check>.txt).
	Baselines map[string][]string `json:"baselines,omitempty"`
	// BaseConfig is the project's .baton.toml as it is on the base commit of the run (nil = read it
	// from the tree). The server role sets it so the agent's own copy never decides what the gate runs.
	BaseConfig *string `json:"base_config,omitempty"`
	// Base is the commit the run's work started from ("" = none): the gate then blocks only on
	// what the work introduced (gate.PlanBase, T-69). Baton sets it, never the agent.
	Base string `json:"base,omitempty"`
	// Tip is the run branch's commit as Baton or the runner resolved it ("" = the clone's HEAD, the
	// agent's own baton-gate): the gate scans base..tip and first checks that HEAD is the tip and no
	// tracked file differs from it.
	Tip string `json:"tip,omitempty"`
}

// LoadInputs reads a project's policy and baselines.
func LoadInputs(db *state.DB, cfg config.Config, projectID string) (Inputs, error) {
	pol, err := LoadPolicy(db, projectID)
	if err != nil {
		return Inputs{}, err
	}
	bl, err := loadBaselines(baselineDir(cfg, projectID))
	if err != nil {
		return Inputs{}, err
	}
	return Inputs{Policy: pol, Baselines: bl}, nil
}

func baselineDir(cfg config.Config, projectID string) string {
	return filepath.Join(cfg.DataDir, "baselines", projectID)
}

// loadBaselines reads every <check>.txt in dir (a missing dir: none).
func loadBaselines(dir string) (map[string][]string, error) {
	names, err := filepath.Glob(filepath.Join(dir, "*.txt"))
	if err != nil {
		return nil, err
	}
	var out map[string][]string
	for _, n := range names {
		check := strings.TrimSuffix(filepath.Base(n), ".txt")
		known, err := gate.LoadBaseline(dir, check)
		if err != nil {
			return nil, err
		}
		if out == nil {
			out = map[string][]string{}
		}
		out[check] = slices.Sorted(maps.Keys(known))
	}
	return out, nil
}

// Plan is gate.Plan with in's policy and baselines applied.
func Plan(root, mode string, files []string, in Inputs) []gate.Check {
	checks := gate.PlanBase(root, mode, files, in.Policy, in.BaseConfig, in.Base, in.Tip)
	for i := range checks {
		if checks[i].Format == "" {
			continue
		}
		if known, ok := in.Baselines[checks[i].Name]; ok {
			m := make(map[string]bool, len(known))
			for _, k := range known {
				m[k] = true
			}
			checks[i].Baseline = m
		}
	}
	return checks
}

// RunInputs runs the gate for root in mode with in instead of the state DB
// (the runner's sandbox); nothing is recorded (Baton calls Record). env is
// the base environment of the check commands (nil = os.Environ()).
func RunInputs(ctx context.Context, root, mode string, in Inputs, env []string) []gate.Result {
	return gate.RunEnv(ctx, root, Plan(root, mode, nil, in), env)
}

// Record stores one gate_runs row per result and a "gate" event. Failures
// are ignored: a broken state DB must not change the gate's verdict.
func Record(db *state.DB, projectID, mode string, results []gate.Result) {
	now := time.Now().Unix()
	for _, r := range results {
		_, _ = db.Exec(`INSERT INTO gate_runs (ts, project_id, mode, check_name, ok, blocking, skipped) VALUES (?,?,?,?,?,?,?)`,
			now, projectID, mode, r.Check, r.OK, r.Blocking, r.Skipped)
	}
	verdict := "passed"
	if gate.ExitCode(results) != 0 {
		verdict = "failed"
	}
	_ = events.Record(db, "gate", projectID, fmt.Sprintf("%s check %s", mode, verdict))
}

// Missing returns the tools reported missing by the results, in order.
func Missing(results []gate.Result) []string {
	var out []string
	for _, r := range results {
		if r.Missing != "" {
			out = append(out, r.Missing)
		}
	}
	return out
}
