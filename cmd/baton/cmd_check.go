package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"baton/internal/backlog"
	"baton/internal/checkrun"
	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/gate"
	"baton/internal/projects"
	"baton/internal/state"
)

func init() {
	register("check", "run quality gates: baton check [--staged|--full] [--hook] [--inputs FILE] [path]", cmdCheck)
	register("init", "set up a repo: BACKLOG.md, pre-commit hook, tracked: baton init [path]", cmdInit)
	register("baseline", "record current linter findings so only new ones fail: baton baseline [path]", cmdBaseline)
}

// onMissing turns a missing tool into a proposal; set by the audit wiring.
var onMissing func(db *state.DB, p projects.Project, tool string)

func repoRoot(arg string) (string, error) {
	if arg == "" {
		arg = "."
	}
	abs, err := filepath.Abs(arg)
	if err != nil {
		return "", err
	}
	out, err := gitOut(abs, "rev-parse", "--show-toplevel")
	if err != nil {
		return abs, nil //nolint:nilerr // not a git repo: use the folder itself
	}
	return out, nil
}

func cmdCheck(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	staged := fs.Bool("staged", false, "fast set on staged changes (pre-commit)")
	full := fs.Bool("full", false, "full set")
	hook := fs.Bool("hook", false, "called from the pre-commit hook")
	inputs := fs.String("inputs", "", "an agent's own gate (baton-gate): the full gate with the run's inputs from FILE; opens no state or credentials")
	pos, err := splitFlags(fs, args)
	if err != nil {
		return 2
	}
	root, err := repoRoot(first(pos))
	if err != nil {
		return fail(err)
	}
	if *inputs != "" {
		return checkInputs(root, *inputs, out)
	}
	mode := gate.ModeFast
	if *full || (!*staged && !*hook) {
		mode = gate.ModeFull
	}
	// State is optional for the hook: a broken state DB must not block commits.
	var db *state.DB
	var cfg config.Config
	if e, envErr := openEnv(); envErr == nil {
		defer e.close()
		db, cfg = e.db, e.cfg
	} else {
		// The check still runs (a commit is not blocked by Baton's own setup), but without the state's
		// baselines and policy, and the reason is said instead of swallowed.
		fmt.Fprintf(out, "warning: Baton's state is not available, so the check runs without it: %v\n", envErr)
	}
	results, p, err := checkrun.Run(context.Background(), db, cfg, root, mode)
	if err != nil {
		return fail(err)
	}
	fmt.Fprint(out, gate.Format(results))
	if d := gate.Details(results); d != "" {
		fmt.Fprint(out, d)
	}
	if p.ID != "" && onMissing != nil {
		for _, tool := range checkrun.Missing(results) {
			onMissing(db, p, tool)
		}
	}
	return gate.ExitCode(results)
}

// maxGateInputs bounds the inputs file of `baton check --inputs`.
const maxGateInputs = 16 << 20

// checkInputs is `baton check --inputs FILE`, the agent's gate (dispatch.GateTool, T-70): the full gate
// in root with the policy, baselines, gate configuration and base Baton wrote to FILE for the run. It
// reads nothing else of Baton's (no config, state database or credentials) and changes nothing; Baton
// runs its own gate after the run.
func checkInputs(root, file string, out io.Writer) int {
	f, err := os.Open(file)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = f.Close() }()
	var in checkrun.Inputs
	if err := json.NewDecoder(io.LimitReader(f, maxGateInputs)).Decode(&in); err != nil {
		return fail(fmt.Errorf("gate inputs %s: %w", file, err))
	}
	results := checkrun.RunInputs(context.Background(), root, gate.ModeFull, in, os.Environ())
	fmt.Fprint(out, gate.Format(results))
	if d := gate.Details(results); d != "" {
		fmt.Fprint(out, d)
	}
	return gate.ExitCode(results)
}

func cmdInit(args []string, out io.Writer) int {
	root, err := repoRoot(first(args))
	if err != nil {
		return fail(err)
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	if _, err := scan(e); err != nil {
		return fail(err)
	}
	p, ok := projects.ForPath(e.db, root)
	if !ok {
		return fail(notUnderRoot(root, e.cfg.Roots))
	}
	st := backlog.OpenStore(p.Path)
	if _, err := os.Stat(st.Path()); os.IsNotExist(err) {
		if err := st.Update(func(d *backlog.Document) error {
			*d = *backlog.New()
			return nil
		}); err != nil {
			return fail(err)
		}
		fmt.Fprintln(out, "created", st.Path())
	}
	if p.Git {
		switch err := gate.InstallHook(p.Path); {
		case errors.Is(err, gate.ErrHooksPathSet):
			fmt.Fprintln(out, "warning:", err)
		case err != nil:
			return fail(err)
		default:
			fmt.Fprintln(out, "pre-commit hook installed")
		}
	} else {
		fmt.Fprintln(out, "not a git repo: no hook installed")
	}
	if err := projects.SetTrack(e.db, p.ID, projects.TrackTracked); err != nil {
		return fail(err)
	}
	_ = events.Record(e.db, "init", p.ID, "project initialised")
	fmt.Fprintln(out, "tracked", p.Name)
	return 0
}

// notUnderRoot explains how to make a folder a project: Baton only knows folders under a root
// listed in config.toml, and the built-in roots are not where a new user keeps code.
func notUnderRoot(path string, roots []config.Root) error {
	var paths []string
	for _, r := range roots {
		paths = append(paths, r.Path)
	}
	return fmt.Errorf("%s is not under a baton root (roots: %s); add the folder that holds your projects to %s, for example:\n\n[[roots]]\npath = %q\nprofile = \"private\"",
		path, strings.Join(paths, ", "), config.DefaultPath(), filepath.Dir(path))
}

func cmdBaseline(args []string, out io.Writer) int {
	root, err := repoRoot(first(args))
	if err != nil {
		return fail(err)
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	p, ok := projects.ForPath(e.db, root)
	if !ok {
		return fail(fmt.Errorf("%s is not a known project; run baton scan", root))
	}
	dir := filepath.Join(e.cfg.DataDir, "baselines", p.ID)
	for _, c := range gate.BaselineChecks {
		if err := gate.Baseline(context.Background(), root, c, dir); err != nil {
			fmt.Fprintf(out, "skip %-16s %v\n", c, err)
			continue
		}
		fmt.Fprintf(out, "ok   %-16s baseline recorded\n", c)
	}
	return 0
}

func first(s []string) string {
	if len(s) > 0 {
		return s[0]
	}
	return ""
}
