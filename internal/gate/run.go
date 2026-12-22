// Package gate plans and runs a project's quality checks and manages baton's
// pre-commit hook. It has no state DB and no CLI: callers pass the per-repo
// policy in, record gate runs, and turn Result.Missing into proposals.
package gate

import (
	"baton/internal/gitenv"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Modes for Plan.
const (
	ModeFast = "fast" // pre-commit, narrowed to staged files
	ModeFull = "full" // whole project
)

// Per-check timeouts.
const (
	FastTimeout = 60 * time.Second
	FullTimeout = 10 * time.Minute
)

// MaxOutputLines is how many trailing output lines a Result keeps.
const MaxOutputLines = 40

// Check is one planned command.
type Check struct {
	Name     string   // policy key and baseline file name, e.g. "golangci-lint"
	Dir      string   // working dir relative to the project root ("" = root)
	Cmd      []string // argv; a relative argv[0] containing "/" resolves against Dir
	Env      []string // extra KEY=VALUE entries
	Blocking bool     // a failure blocks (exit code 1)
	// Needs is the binary the check requires: a PATH name, or a path relative
	// to Dir when it contains "/". Missing -> skipped, Result.Missing = base name.
	Needs string
	// NeedsModule is reported as missing when the command exits 127
	// (a component inside the tool, e.g. the PSScriptAnalyzer module).
	NeedsModule string
	Skip        string          // non-empty: not run, reported as skip with this reason
	Format      string          // findings parser: ruff, eslint, shellcheck, psscriptanalyzer
	Baseline    map[string]bool // known findings; when set, only new findings fail
	// Changed (a gate against a base, T-69) are the files the run changed since its base: a
	// finding in any other file was there before the run and does not fail the check.
	Changed map[string]bool
	// Existing marks a check that reports what was already wrong at the base (gitleaks-existing,
	// tls-existing): never blocking, and a failure is PreExisting.
	Existing     bool
	FailOnOutput bool // non-empty output is a failure (gofmt -l)
	// FailOutput: output matching it is a failure whatever the exit code (gitleaks' error lines).
	FailOutput *regexp.Regexp
	OKExit     []int         // extra exit codes that count as success
	Timeout    time.Duration // 0 = FastTimeout
	// Prepare, when set, adjusts the command before it starts (the runner
	// places it into the run's cgroup).
	Prepare func(cmd *exec.Cmd) `json:"-"`

	native func(ctx context.Context, root string) (output string, ok bool)
}

// Result is the outcome of one check.
type Result struct {
	Check    string
	Dir      string
	OK       bool
	Skipped  bool
	Blocking bool // a failed blocking result fails the gate
	Missing  string
	Output   string // last MaxOutputLines lines
	Dur      time.Duration
	// PreExisting: the check would have blocked, but every finding it reports was already there at
	// the run's base (T-69). The gate passes; Baton files one held fix task for it.
	PreExisting bool
}

// Status is "ok", "warn", "FAIL" or "skip".
func (r Result) Status() string {
	switch {
	case r.Skipped:
		return "skip"
	case r.OK:
		return "ok"
	case r.Blocking:
		return "FAIL"
	default:
		return "warn"
	}
}

// Label is the check name with its directory, e.g. "eslint (web)".
func (r Result) Label() string {
	if r.Dir == "" {
		return r.Check
	}
	return r.Check + " (" + r.Dir + ")"
}

// Run executes checks in order. After a blocking failure the remaining checks
// are reported as skipped.
func Run(ctx context.Context, root string, checks []Check) []Result {
	return RunEnv(ctx, root, checks, nil)
}

// RunEnv is Run with env as the base environment of every command (nil =
// os.Environ()); Check.Env entries are added on top.
func RunEnv(ctx context.Context, root string, checks []Check, env []string) []Result {
	results := make([]Result, 0, len(checks))
	stopped := ""
	for _, c := range checks {
		if stopped != "" {
			results = append(results, Result{Check: c.Name, Dir: c.Dir, Skipped: true, Blocking: c.Blocking,
				Output: "not run: " + stopped + " failed"})
			continue
		}
		r, _ := runOne(ctx, root, c, env)
		r.Output = tail(r.Output, MaxOutputLines)
		results = append(results, r)
		if r.Status() == "FAIL" {
			stopped = r.Label()
		}
	}
	return results
}

// ExitCode is 1 when any blocking check failed, else 0.
func ExitCode(results []Result) int {
	for _, r := range results {
		if r.Status() == "FAIL" {
			return 1
		}
	}
	return 0
}

// Format renders one line per check: status, label, and a short detail.
func Format(results []Result) string {
	var b strings.Builder
	for _, r := range results {
		detail := firstLine(r.Output)
		if r.Status() == "ok" {
			detail = r.Dur.Round(time.Millisecond).String()
		}
		fmt.Fprintf(&b, "%-4s %-24s %s\n", r.Status(), r.Label(), detail)
	}
	return b.String()
}

// Details renders the kept output of failed and warning checks.
func Details(results []Result) string {
	var b strings.Builder
	for _, r := range results {
		if s := r.Status(); s != "FAIL" && s != "warn" {
			continue
		}
		fmt.Fprintf(&b, "--- %s %s\n", r.Status(), r.Label())
		for _, l := range strings.Split(r.Output, "\n") {
			b.WriteString("    " + l + "\n")
		}
	}
	return b.String()
}

// runOne runs a check and returns its result with the full output, plus the
// parsed findings when the check has a Format.
// env is the base environment (nil = os.Environ()).
func runOne(ctx context.Context, root string, c Check, env []string) (r Result, findings []string) {
	r = Result{Check: c.Name, Dir: c.Dir, Blocking: c.Blocking}
	if c.Skip != "" {
		r.Skipped, r.Output = true, c.Skip
		return r, nil
	}
	start := time.Now()
	defer func() { r.Dur = time.Since(start) }()
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = FastTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if c.native != nil {
		r.Output, r.OK = c.native(cctx, root)
		r.PreExisting = c.Existing && !r.OK
		return r, nil
	}
	workdir := filepath.Join(root, filepath.FromSlash(c.Dir))
	if m := missingTool(workdir, c.Needs); m != "" {
		r.Skipped, r.Missing, r.Output = true, m, m+" not installed"
		return r, nil
	}
	if len(c.Cmd) == 0 {
		r.Output = "empty command"
		return r, nil
	}
	out, code, err := execute(cctx, workdir, c, env)
	switch {
	case errors.Is(cctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil:
		r.Output = out + fmt.Sprintf("\ntimed out after %s", timeout)
	case ctx.Err() != nil:
		r.Output = out + "\ncancelled"
	case code == 127 && c.NeedsModule != "":
		r.Skipped, r.Missing, r.Output = true, c.NeedsModule, c.NeedsModule+" not installed\n"+out
	case err != nil && code < 0:
		r.Output = out + "\n" + err.Error()
	default:
		r.OK = code == 0 || slices.Contains(c.OKExit, code)
		if c.FailOnOutput && strings.TrimSpace(out) != "" {
			r.OK = false
		}
		if c.FailOutput != nil && c.FailOutput.MatchString(out) {
			r.OK = false
		}
		r.Output = out
	}
	if c.Format != "" && !r.Skipped {
		findings = parseFindings(c.Format, c.Dir, workdir, out)
	}
	if !r.OK && !r.Skipped && (c.Baseline != nil || c.Changed != nil) && len(findings) > 0 {
		filterKnown(&r, c, findings, out)
	}
	r.PreExisting = r.PreExisting || (c.Existing && !r.OK && !r.Skipped)
	return r, findings
}

// filterKnown lets a failed check with findings fail only on new ones: findings in the stored
// baseline are accepted debt, and with a base (c.Changed) a finding in a file the run did not change
// was there before. Pre-existing ones of a check that would have blocked mark the result PreExisting.
func filterKnown(r *Result, c Check, findings []string, out string) {
	var fresh, old []string
	known := 0
	for _, f := range findings {
		switch {
		case c.Baseline[f]:
			known++
		case c.Changed != nil && !c.Changed[findingFile(f)]:
			old = append(old, f)
		default:
			fresh = append(fresh, f)
		}
	}
	if len(fresh) > 0 {
		r.Output = fmt.Sprintf("%d new findings (%d known in baseline, %d in files this run did not change):\n%s",
			len(fresh), known, len(old), strings.Join(fresh, "\n"))
		return
	}
	r.PreExisting = len(old) > 0 && r.Blocking
	r.Blocking = false
	if len(old) == 0 {
		r.Output = fmt.Sprintf("%d known findings (baseline), none new\n%s", known, out)
		return
	}
	r.Output = fmt.Sprintf("%d findings in files this run did not change (there before the run), %d known in baseline, none new:\n%s",
		len(old), known, strings.Join(old, "\n"))
}

// findingFile is the file of a normalized file:rule:message finding.
func findingFile(f string) string {
	file, _, _ := strings.Cut(f, ":")
	return file
}

func execute(ctx context.Context, workdir string, c Check, env []string) (string, int, error) {
	argv0 := c.Cmd[0]
	if strings.Contains(argv0, "/") && !filepath.IsAbs(argv0) {
		argv0 = filepath.Join(workdir, filepath.FromSlash(argv0))
	}
	cmd := exec.CommandContext(ctx, argv0, c.Cmd[1:]...)
	cmd.Dir = workdir
	// gitleaks scans the index being committed and needs git's hook variables
	// (GIT_INDEX_FILE may point at a temporary index). Every other check runs
	// tools that may start git in other repositories (test fixtures), so they
	// get an environment without repository-local git variables.
	base := slices.Clone(env) // appended to below; never alias the caller's slice
	if env == nil {
		base = os.Environ()
	}
	if c.Name != "gitleaks" {
		base = gitenv.Clean(base)
	}
	cmd.Env = append(append(base, "NO_COLOR=1"), c.Env...)
	cmd.WaitDelay = 3 * time.Second
	setProcGroup(cmd)
	if c.Prepare != nil {
		c.Prepare(cmd)
	}
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode(), err
	}
	return string(out), -1, err
}

// missingTool returns the base name of needs when it is not available.
func missingTool(workdir, needs string) string {
	if needs == "" {
		return ""
	}
	if strings.Contains(needs, "/") {
		p := needs
		if !filepath.IsAbs(p) {
			p = filepath.Join(workdir, filepath.FromSlash(needs))
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return ""
		}
		return filepath.Base(needs)
	}
	if _, err := exec.LookPath(needs); err != nil {
		return needs
	}
	return ""
}

// tail keeps the last n lines of s, without a trailing newline.
func tail(s string, n int) string {
	s = strings.TrimRight(s, "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			if len(l) > 120 {
				l = l[:117] + "..."
			}
			return l
		}
	}
	return ""
}
