package gate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// GovulncheckVersion pins golang.org/x/vuln for the govulncheck check. The
// check runs it with `go run`, so only the go toolchain has to be installed;
// the module is fetched once into the module cache.
const GovulncheckVersion = "v1.11.0"

// alwaysBlocking checks block regardless of policy.
var alwaysBlocking = map[string]bool{"gitleaks": true, "tls": true, checkWorktree: true, checkMarkers: true}

// Plan returns the checks for root in mode (ModeFast or ModeFull). In fast
// mode the checks are narrowed to staged (paths relative to root). policy maps
// check name -> blocking; gitleaks and tls always block. A .baton.toml
// [check] fast/full list replaces every check except gitleaks and tls.
func Plan(root, mode string, staged []string, policy map[string]bool) []Check {
	return PlanWith(root, mode, staged, policy, nil)
}

// PlanWith is Plan with the .baton.toml given as text instead of read from root: baseConfig is the
// file as it is on the base branch ("" = the base has none). The server role uses it, because the
// copy in an agent's worktree is the agent's own, and a gate the agent configures is no gate.
// nil reads root/.baton.toml.
func PlanWith(root, mode string, staged []string, policy map[string]bool, baseConfig *string) []Check {
	return PlanBase(root, mode, staged, policy, baseConfig, "", "")
}

// PlanBase is PlanWith for a run's full gate against base, the commit the run's work started from
// (T-69): gitleaks scans only the commits since base, tls only lines whose content is new in their
// file, golangci-lint reports only issues new since base, and the findings of baselined linters in
// files the run did not change are pre-existing. What was already wrong at base is reported by
// gitleaks-existing and tls-existing, which never block. base "" (or a base that is not a commit of
// the repo, or fast mode) plans as PlanWith did: everything found blocks.
//
// tip is the run branch's commit as Baton or the runner resolved it ("" = HEAD, the agent's own
// baton-gate). A full gate with a tip first checks that HEAD is the tip and no tracked file is changed
// (the files on disk are what the other checks run on), and leaves out the secret and TLS scans:
// Baton runs those on its own copy of the tip (SecurityScan). The checks that stay (tests, linters)
// run what the agent wrote, so they are no security control.
func PlanBase(root, mode string, staged []string, policy map[string]bool, baseConfig *string, base, tip string) []Check {
	full := mode == ModeFull
	since := ""
	if full && base != "" && isCommit(root, base) {
		since = base
	}
	checks := []Check{gitleaksCheck(root, full), tlsCheck(full)}
	switch {
	case since != "" && tip != "":
		// A run's gate in the agent's clone: the secret and TLS scans run on Baton's own copy of the
		// tip (SecurityScan), never here, where the agent controls config, attributes and index.
		checks = nil
	case since != "":
		// The agent's own baton-gate: the same scans in its clone, advisory.
		checks = []Check{gitleaksSince(since, "HEAD"), gitleaksExisting(since), tlsSince(since), tlsExisting(since), markersSince(since, "HEAD")}
	}
	if full && tip != "" {
		checks = append([]Check{worktreeCheck(tip)}, checks...)
	}

	var cfg RepoConfig
	var err error
	if baseConfig != nil {
		if *baseConfig != "" {
			cfg, err = ParseRepoConfig(*baseConfig)
		}
	} else {
		cfg, err = LoadRepoConfig(root)
	}
	override := cfg.Check.Fast
	if full {
		override = cfg.Check.Full
	}
	switch {
	case err != nil:
		msg := err.Error()
		checks = append(checks, Check{Name: "baton.toml", native: func(context.Context, string) (string, bool) {
			return msg + "\n(using the default checks)", false
		}})
		checks = append(checks, defaultChecks(root, full, staged)...)
	case len(override) > 0:
		for _, argv := range override {
			if len(argv) == 0 {
				continue
			}
			checks = append(checks, Check{Name: strings.Join(argv, " "), Cmd: slices.Clone(argv), Needs: argv[0]})
		}
	default:
		checks = append(checks, defaultChecks(root, full, staged)...)
	}

	var changed map[string]bool
	if since != "" {
		changed = changedSince(root, since, tip)
	}
	for i := range checks {
		c := &checks[i]
		c.Blocking = !c.Existing && (alwaysBlocking[c.Name] || policy[c.Name])
		if since != "" && c.Format != "" {
			c.Changed = changed
		}
		if since != "" && c.Name == "golangci-lint" && len(c.Cmd) > 1 && c.Cmd[0] == "golangci-lint" {
			c.Cmd = append([]string{"golangci-lint", "run", "--new-from-rev=" + since}, c.Cmd[2:]...)
		}
		if c.Timeout == 0 {
			c.Timeout = FastTimeout
			if full {
				c.Timeout = FullTimeout
			}
		}
	}
	return checks
}

func defaultChecks(root string, full bool, staged []string) []Check {
	all := listFiles(root, true)
	scope := staged // files a check looks at
	if full {
		scope = listFiles(root, false)
	}
	var checks []Check
	for _, u := range units(root, all) {
		var cs []Check
		files := inUnit(scope, u.Dir)
		switch u.Type {
		case TypeGo:
			cs = goChecks(root, full, files)
		case TypePython:
			cs = pythonChecks(filepath.Join(root, u.Dir), full, files, inUnit(all, u.Dir))
		case TypeTS:
			cs = tsChecks(filepath.Join(root, u.Dir), full, files)
		case TypePowerShell:
			cs = psChecks(files)
		case TypeShell:
			cs = shellChecks(files)
		}
		for _, c := range cs {
			c.Dir = u.Dir
			checks = append(checks, c)
		}
	}
	return checks
}

// ExistingSuffix ends the name of a check that reports what was already wrong at a run's base.
const ExistingSuffix = "-existing"

// historyEnv makes git read the history as committed: an agent can write replace refs and a grafts
// file into its clone, which could otherwise present a commit of its own as the base (and so its
// findings as pre-existing).
// GIT_GRAFT_FILE names a path that cannot exist: no grafts are read, and git prints no deprecation
// hint (it does for an existing file, even an empty one).
var historyEnv = []string{"GIT_NO_REPLACE_OBJECTS=1", "GIT_GRAFT_FILE=" + filepath.Join(os.DevNull, "no-grafts")}

// gitleaksErrRe matches gitleaks' error log lines. gitleaks exits 0 after "0 commits scanned" when git
// writes anything to stderr (a grafts file in the repository is enough): an error line fails the
// check instead of passing it.
var gitleaksErrRe = regexp.MustCompile(`(?m)^\S*\s*ERR\b`)

// gitleaksSince scans only the commits after base up to tip: what the run's commits add. -m shows
// merge commits against each parent, so what a merge resolution adds is scanned too.
func gitleaksSince(base, tip string) Check {
	return Check{Name: "gitleaks", Cmd: []string{"gitleaks", "git", "--redact", "--no-banner", "--log-opts=-m " + base + ".." + tip, "."}, Needs: "gitleaks",
		Env: historyEnv, FailOutput: gitleaksErrRe}
}

// gitleaksExisting scans base's own history: whatever it finds was there before the run.
func gitleaksExisting(base string) Check {
	return Check{Name: "gitleaks" + ExistingSuffix, Cmd: []string{"gitleaks", "git", "--redact", "--no-banner", "--log-opts=-m " + base, "."}, Needs: "gitleaks",
		Existing: true, Env: historyEnv, FailOutput: gitleaksErrRe}
}

// Names of the checks a gate against a base adds.
const (
	checkWorktree = "worktree"
	checkMarkers  = "allow-markers"
)

// worktreeCheck fails unless HEAD is tip and no tracked file differs from it: the files the other
// checks read are then the tip's.
func worktreeCheck(tip string) Check {
	return Check{Name: checkWorktree, native: func(_ context.Context, root string) (string, bool) {
		head, err := gitHistory(root, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			return "HEAD unreadable: " + err.Error(), false
		}
		want, err := gitHistory(root, "rev-parse", "--verify", tip+"^{commit}")
		if err != nil {
			return "the run's branch tip " + tip + " is not a commit here: " + err.Error(), false
		}
		if strings.TrimSpace(head) != strings.TrimSpace(want) {
			return fmt.Sprintf("HEAD is %s, not the run branch's tip %s: the gate checks the branch Baton takes", strings.TrimSpace(head), strings.TrimSpace(want)), false
		}
		out, err := gitHistory(root, "status", "--porcelain", "--untracked-files=no")
		if err != nil {
			return "git status: " + err.Error(), false
		}
		if strings.TrimSpace(out) != "" {
			return "tracked files differ from the branch tip (commit or discard them):\n" + out, false
		}
		return "", true
	}}
}

// gitleaksExceptions are the files that tell gitleaks what to ignore.
var gitleaksExceptions = []string{".gitleaksignore", ".gitleaks.toml"}

// gitleaksAllow is gitleaks' inline allow marker.
const gitleaksAllow = "gitleaks:allow"

// markersSince fails when the run's commits add a gate exception: a gitleaks:allow or baton:allow-tls
// marker on a code line, or a changed .gitleaksignore or .gitleaks.toml. Only the owner adds those; with
// them unchanged, the copies gitleaks reads are the base's.
func markersSince(base, tip string) Check {
	return Check{Name: checkMarkers, native: func(_ context.Context, root string) (string, bool) {
		names, err := gitHistory(root, "diff", "--name-only", "--no-renames", base, tip, "--")
		if err != nil {
			return "git diff: " + err.Error(), false
		}
		var found []string
		for _, f := range strings.Split(strings.TrimSpace(names), "\n") {
			if slices.Contains(gitleaksExceptions, path.Base(f)) {
				found = append(found, f+": gitleaks' ignore list or configuration changed")
			}
		}
		diff, err := gitHistory(root, "diff", "-U0", "--no-color", "--no-ext-diff", "--no-renames", base, tip, "--")
		if err != nil {
			return "git diff: " + err.Error(), false
		}
		file := ""
		for _, l := range strings.Split(diff, "\n") {
			switch {
			case strings.HasPrefix(l, "+++ "):
				file = strings.TrimPrefix(strings.TrimPrefix(l, "+++ "), "b/")
			case strings.HasPrefix(l, "+") && !tlsSkipFile(file):
				if strings.Contains(l, gitleaksAllow) || strings.Contains(l, tlsAllow) {
					found = append(found, file+": "+strings.TrimSpace(l[1:]))
				}
			}
		}
		if len(found) == 0 {
			return "", true
		}
		return fmt.Sprintf("this run adds %d gate exceptions; only the owner adds them (remove them, or the owner merges by hand):\n%s",
			len(found), strings.Join(found, "\n")), false
	}}
}

// gitHistory is git for what is compared with a base: replace refs and grafts off (historyEnv).
func gitHistory(root string, args ...string) (string, error) {
	return gitWith(root, historyEnv, args...)
}

// isCommit reports whether rev names a commit of the repo at root.
func isCommit(root, rev string) bool {
	if strings.HasPrefix(rev, "-") {
		return false
	}
	_, err := gitHistory(root, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	return err == nil
}

// changedSince lists the files (relative to root, slash-separated) that differ between base and tip
// ("" = HEAD).
func changedSince(root, base, tip string) map[string]bool {
	if tip == "" {
		tip = "HEAD"
	}
	out, err := gitHistory(root, "diff", "--name-only", "--no-renames", "--relative", base, tip, "--")
	if err != nil {
		return nil // unreadable: no file is known unchanged, every finding counts as new (fail closed)
	}
	m := map[string]bool{}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if l != "" {
			m[l] = true
		}
	}
	return m
}

func gitleaksCheck(root string, full bool) Check {
	cmd := []string{"gitleaks", "git", "--pre-commit", "--staged", "--redact", "--no-banner", "."}
	if full {
		cmd = []string{"gitleaks", "git", "--redact", "--no-banner", "."}
		if !isGitRepo(root) {
			cmd = []string{"gitleaks", "dir", "--redact", "--no-banner", "."}
		}
	}
	return Check{Name: "gitleaks", Cmd: cmd, Needs: "gitleaks", FailOutput: gitleaksErrRe}
}

func goChecks(root string, full bool, files []string) []Check {
	if full {
		goFiles := filterExt(files, goExts...)
		cs := []Check{}
		if len(goFiles) > 0 {
			cs = append(cs, Check{Name: "gofmt", Cmd: append([]string{"gofmt", "-l"}, goFiles...), Needs: "gofmt", FailOnOutput: true})
		}
		return append(cs,
			Check{Name: "go-vet", Cmd: []string{"go", "vet", "./..."}, Needs: "go"},
			Check{Name: "golangci-lint", Cmd: []string{"golangci-lint", "run", "./..."}, Needs: "golangci-lint"},
			Check{Name: "go-test", Cmd: []string{"go", "test", "-race", "./..."}, Needs: "go"},
			Check{Name: "govulncheck", Cmd: []string{"go", "run", "golang.org/x/vuln/cmd/govulncheck@" + GovulncheckVersion, "./..."}, Needs: "go"},
		)
	}
	goFiles := filterExt(files, goExts...)
	if len(goFiles) == 0 {
		return nil
	}
	var pkgs []string
	for _, f := range goFiles {
		d := path.Dir(f)
		if d == "." {
			pkgs = append(pkgs, ".")
		} else {
			pkgs = append(pkgs, "./"+d)
		}
	}
	slices.Sort(pkgs)
	pkgs = slices.Compact(pkgs)
	lint := []string{"golangci-lint", "run"}
	if hasHead(root) {
		lint = append(lint, "--new-from-rev=HEAD")
	}
	return []Check{
		{Name: "gofmt", Cmd: append([]string{"gofmt", "-l"}, goFiles...), Needs: "gofmt", FailOnOutput: true},
		{Name: "go-vet", Cmd: append([]string{"go", "vet"}, pkgs...), Needs: "go"},
		{Name: "golangci-lint", Cmd: append(lint, pkgs...), Needs: "golangci-lint"},
		{Name: "go-test", Cmd: append([]string{"go", "test"}, pkgs...), Needs: "go"},
	}
}

// venvBin prefers the project's .venv tool over the one on PATH.
func venvBin(dir, name string) string {
	if fileExists(filepath.Join(dir, ".venv", "bin", name)) {
		return ".venv/bin/" + name
	}
	return name
}

func pythonChecks(dir string, full bool, files, unitFiles []string) []Check {
	ruff, pytest := venvBin(dir, "ruff"), venvBin(dir, "pytest")
	if full {
		cs := []Check{
			{Name: "ruff", Cmd: []string{ruff, "check", "--output-format=concise", "."}, Needs: ruff, Format: "ruff"},
			{Name: "pytest", Cmd: []string{pytest, "-q"}, Needs: pytest, OKExit: []int{5}},
		}
		if mypyConfigured(dir) {
			mypy := venvBin(dir, "mypy")
			cs = append(cs, Check{Name: "mypy", Cmd: []string{mypy, "."}, Needs: mypy})
		}
		audit := venvBin(dir, "pip-audit")
		return append(cs, Check{Name: "pip-audit", Cmd: []string{audit}, Needs: audit})
	}
	py := filterExt(files, pyExts...)
	if len(py) == 0 {
		return nil
	}
	cs := []Check{{Name: "ruff", Cmd: append([]string{ruff, "check", "--output-format=concise"}, py...), Needs: ruff, Format: "ruff"}}
	if tests := mapTests(py, unitFiles); len(tests) > 0 {
		cs = append(cs, Check{Name: "pytest", Cmd: append([]string{pytest, "-x", "-q"}, tests...), Needs: pytest, OKExit: []int{5}})
	} else {
		cs = append(cs, Check{Name: "pytest", Skip: "no mapped tests"})
	}
	return cs
}

func isPyTest(base string) bool {
	return strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py")
}

// mapTests returns test files for changed modules: changed test files
// themselves, and test_<mod>.py / <mod>_test.py anywhere in the unit.
func mapTests(changed, all []string) []string {
	byName := map[string][]string{}
	for _, f := range filterExt(all, pyExts...) {
		if b := path.Base(f); isPyTest(b) {
			byName[b] = append(byName[b], f)
		}
	}
	var out []string
	for _, f := range changed {
		b := path.Base(f)
		if isPyTest(b) {
			out = append(out, f)
			continue
		}
		mod := strings.TrimSuffix(b, ".py")
		if mod == "__init__" || mod == "conftest" {
			continue
		}
		out = append(out, byName["test_"+mod+".py"]...)
		out = append(out, byName[mod+"_test.py"]...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func mypyConfigured(dir string) bool {
	if fileExists(filepath.Join(dir, "mypy.ini")) || fileExists(filepath.Join(dir, ".mypy.ini")) {
		return true
	}
	b, err := os.ReadFile(filepath.Join(dir, "pyproject.toml"))
	return err == nil && strings.Contains(string(b), "[tool.mypy")
}

func tsChecks(dir string, full bool, files []string) []Check {
	var cs []Check
	hasTSConfig := fileExists(filepath.Join(dir, "tsconfig.json"))
	tsc := Check{Name: "tsc", Cmd: []string{"npx", "--no-install", "tsc", "--noEmit"}, Needs: "node_modules/.bin/tsc"}
	eslint := Check{Name: "eslint", Needs: "node_modules/.bin/eslint", Format: "eslint"}
	if full {
		if hasTSConfig {
			cs = append(cs, tsc)
		}
		eslint.Cmd = []string{"npx", "--no-install", "eslint", "."}
		cs = append(cs, eslint)
		if hasTestScript(dir) {
			cs = append(cs, Check{Name: "npm-test", Cmd: []string{"npm", "test", "--silent"}, Needs: "npm"})
		}
		if fileExists(filepath.Join(dir, "package-lock.json")) {
			cs = append(cs, Check{Name: "npm-audit", Cmd: []string{"npm", "audit", "--omit=dev"}, Needs: "npm"})
		}
		return cs
	}
	if hasTSConfig && len(filterExt(files, tsExts...)) > 0 {
		cs = append(cs, tsc)
	}
	if lint := filterExt(files, lintExts...); len(lint) > 0 {
		eslint.Cmd = append([]string{"npx", "--no-install", "eslint"}, lint...)
		cs = append(cs, eslint)
	}
	return cs
}

func hasTestScript(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return false
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal(b, &pkg) != nil {
		return false
	}
	t := pkg.Scripts["test"]
	return t != "" && !strings.Contains(t, "no test specified")
}

// psScript runs PSScriptAnalyzer over $env:BATON_PS_FILES (newline-separated)
// and prints file:line:rule:message; exit 127 when the module cannot load.
const psScript = `$ErrorActionPreference = 'Stop'
if ($PSStyle) { $PSStyle.OutputRendering = 'PlainText' }
try { Import-Module PSScriptAnalyzer -ErrorAction Stop } catch { [Console]::Error.WriteLine("PSScriptAnalyzer module not available: $_"); exit 127 }
$found = 0
foreach ($f in ($env:BATON_PS_FILES -split "` + "`" + `n")) {
  if (-not $f) { continue }
  foreach ($r in (Invoke-ScriptAnalyzer -Path $f)) {
    $found++
    '{0}:{1}:{2}:{3}' -f $f, $r.Line, $r.RuleName, ($r.Message -replace '\s+', ' ')
  }
}
if ($found -gt 0) { exit 1 }
`

func psChecks(files []string) []Check {
	ps := filterExt(files, psExts...)
	if len(ps) == 0 {
		return nil
	}
	return []Check{{
		Name:        "psscriptanalyzer",
		Cmd:         []string{"pwsh", "-NoProfile", "-NonInteractive", "-Command", psScript},
		Env:         []string{"BATON_PS_FILES=" + strings.Join(ps, "\n")},
		Needs:       "pwsh",
		NeedsModule: "PSScriptAnalyzer",
		Format:      "psscriptanalyzer",
	}}
}

func shellChecks(files []string) []Check {
	var cs []Check
	if sh := filterExt(files, shellExts...); len(sh) > 0 {
		cs = append(cs, Check{Name: "shellcheck", Cmd: append([]string{"shellcheck", "-f", "gcc"}, sh...), Needs: "shellcheck", Format: "shellcheck"})
	}
	// shellcheck does not support zsh; a syntax check is the useful minimum.
	if zsh := filterExt(files, ".zsh"); len(zsh) > 0 {
		cs = append(cs, Check{Name: "zsh-syntax",
			Cmd:   append([]string{"sh", "-c", `rc=0; for f; do zsh -n "$f" || rc=1; done; exit $rc`, "sh"}, zsh...),
			Needs: "zsh"})
	}
	return cs
}
