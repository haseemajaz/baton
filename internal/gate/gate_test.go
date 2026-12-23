package gate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"baton/internal/gitenv/gitenvtest"
)

func TestMain(m *testing.M) {
	gitenvtest.DropInjectedConfig()
	// Keep the developer's global git config (hooksPath, signing, templates) out of the temp repos.
	_ = os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	_ = os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.Exit(m.Run())
}

func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "commit.gpgsign", "false")
	return dir
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commitAll(t *testing.T, root string) {
	t.Helper()
	runGit(t, root, "add", "-A")
	runGit(t, root, "commit", "-q", "--no-verify", "-m", "init")
}

func needBin(t *testing.T, bins ...string) {
	t.Helper()
	for _, b := range bins {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not installed", b)
		}
	}
}

func findCheck(checks []Check, name string) (Check, bool) {
	for _, c := range checks {
		if c.Name == name {
			return c, true
		}
	}
	return Check{}, false
}

func names(checks []Check) []string {
	out := make([]string, 0, len(checks))
	for _, c := range checks {
		out = append(out, c.Name)
	}
	return out
}

func TestDetectTypes(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"empty", map[string]string{"README.md": "x"}, nil},
		{"go", map[string]string{"go.mod": "module x\n"}, []string{"go"}},
		{"python", map[string]string{"pyproject.toml": "[project]\n"}, []string{"python"}},
		{"ts", map[string]string{"package.json": "{}"}, []string{"ts"}},
		{"ts in subdir", map[string]string{"go.mod": "module x\n", "web/package.json": "{}"}, []string{"go", "ts"}},
		{"powershell", map[string]string{"scripts/a.ps1": "Write-Output 1\n"}, []string{"powershell"}},
		{"shell", map[string]string{"run.sh": "#!/bin/sh\n", "x.zsh": "echo\n"}, []string{"shell"}},
		{"node_modules ignored", map[string]string{"node_modules/package.json": "{}"}, nil},
		{"all", map[string]string{
			"go.mod": "module x\n", "py/pyproject.toml": "", "package.json": "{}", "a.psm1": "", "b.sh": "",
		}, []string{"go", "python", "ts", "powershell", "shell"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newRepo(t)
			for p, c := range tt.files {
				writeFile(t, root, p, c)
			}
			got := Detect(root)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("Detect = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPlanFastGoOnlyChangedPkgs(t *testing.T) {
	root := newRepo(t)
	writeFile(t, root, "go.mod", "module tmp\n\ngo 1.27\n")
	writeFile(t, root, "a/a.go", "package a\n\nfunc A() int { return 1 }\n")
	writeFile(t, root, "b/b.go", "package b\n\nfunc B() int { return 2 }\n")
	writeFile(t, root, "main.go", "package main\n\nfunc main() {}\n")
	commitAll(t, root)
	writeFile(t, root, "a/a.go", "package a\n\nfunc A() int { return 3 }\n")
	writeFile(t, root, "a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n")
	runGit(t, root, "add", "a")

	staged, err := StagedFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a/a.go", "a/a_test.go"}; !slices.Equal(staged, want) {
		t.Fatalf("StagedFiles = %v, want %v", staged, want)
	}
	checks := Plan(root, ModeFast, staged, nil)
	if got, want := names(checks), []string{"gitleaks", "tls", "gofmt", "go-vet", "golangci-lint", "go-test"}; !slices.Equal(got, want) {
		t.Fatalf("plan = %v, want %v", got, want)
	}
	tests := []struct {
		check string
		want  []string
	}{
		{"gofmt", []string{"gofmt", "-l", "a/a.go", "a/a_test.go"}},
		{"go-vet", []string{"go", "vet", "./a"}},
		{"golangci-lint", []string{"golangci-lint", "run", "--new-from-rev=HEAD", "./a"}},
		{"go-test", []string{"go", "test", "./a"}},
	}
	for _, tt := range tests {
		c, _ := findCheck(checks, tt.check)
		if !slices.Equal(c.Cmd, tt.want) {
			t.Errorf("%s cmd = %v, want %v", tt.check, c.Cmd, tt.want)
		}
		if c.Blocking {
			t.Errorf("%s blocking without policy", tt.check)
		}
		if c.Timeout != FastTimeout {
			t.Errorf("%s timeout = %v", tt.check, c.Timeout)
		}
	}
	// No staged Go files: no Go checks at all.
	if got := names(Plan(root, ModeFast, []string{"README.md"}, nil)); !slices.Equal(got, []string{"gitleaks", "tls"}) {
		t.Fatalf("plan without go files = %v", got)
	}
	full := Plan(root, ModeFull, nil, nil)
	if c, _ := findCheck(full, "go-test"); !slices.Equal(c.Cmd, []string{"go", "test", "-race", "./..."}) || c.Timeout != FullTimeout {
		t.Fatalf("full go-test = %v %v", c.Cmd, c.Timeout)
	}
	// govulncheck runs as a pinned module through the go toolchain, so it
	// needs nothing installed beyond go itself.
	vuln, ok := findCheck(full, "govulncheck")
	if !ok {
		t.Fatal("full plan lacks govulncheck")
	}
	wantVuln := []string{"go", "run", "golang.org/x/vuln/cmd/govulncheck@" + GovulncheckVersion, "./..."}
	if !slices.Equal(vuln.Cmd, wantVuln) || vuln.Needs != "go" {
		t.Fatalf("govulncheck = %v needs %q, want %v needs go", vuln.Cmd, vuln.Needs, wantVuln)
	}
	if !strings.HasPrefix(GovulncheckVersion, "v") || strings.Contains(GovulncheckVersion, "latest") {
		t.Fatalf("GovulncheckVersion %q is not a pinned version", GovulncheckVersion)
	}
}

func TestRunFastGoRepo(t *testing.T) {
	needBin(t, "go", "gofmt")
	if testing.Short() {
		t.Skip("runs the go toolchain")
	}
	root := newRepo(t)
	writeFile(t, root, "go.mod", "module tmp\n\ngo 1.27\n")
	writeFile(t, root, "a/a.go", "package a\n\nfunc A() int { return 1 }\n")
	writeFile(t, root, "b/b.go", "package b\n\nfunc B() int { return 2 }\n")
	writeFile(t, root, "b/b_test.go", "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) { t.Fatal(\"broken\") }\n")
	commitAll(t, root)
	writeFile(t, root, "a/a.go", "package a\n\nfunc A() int {\nreturn 3 }\n") // not gofmt-clean
	runGit(t, root, "add", "a")
	staged, err := StagedFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	var checks []Check
	for _, c := range Plan(root, ModeFast, staged, map[string]bool{"go-test": true}) {
		if c.Name == "gofmt" || c.Name == "go-vet" || c.Name == "go-test" {
			checks = append(checks, c)
		}
	}
	res := Run(context.Background(), root, checks)
	got := map[string]string{}
	for _, r := range res {
		got[r.Check] = r.Status()
	}
	want := map[string]string{"gofmt": "warn", "go-vet": "ok", "go-test": "ok"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %s, want %s\n%s", k, got[k], v, Format(res)+Details(res))
		}
	}
	if ExitCode(res) != 0 {
		t.Fatalf("exit = %d", ExitCode(res))
	}
}

func TestGolangciNewFromRev(t *testing.T) {
	needBin(t, "go", "golangci-lint")
	if testing.Short() {
		t.Skip("runs golangci-lint")
	}
	root := newRepo(t)
	writeFile(t, root, "go.mod", "module tmp\n\ngo 1.27\n")
	writeFile(t, root, "a/a.go", "package a\n\nimport \"os\"\n\nfunc A() { os.Remove(\"x\") }\n") // existing errcheck issue
	commitAll(t, root)
	writeFile(t, root, "a/b.go", "package a\n\nfunc B() int { return 1 }\n")
	runGit(t, root, "add", "a")
	staged, _ := StagedFiles(root)
	c, ok := findCheck(Plan(root, ModeFast, staged, map[string]bool{"golangci-lint": true}), "golangci-lint")
	if !ok {
		t.Fatal("no golangci-lint check")
	}
	res := Run(context.Background(), root, []Check{c})
	if res[0].Status() != "ok" {
		t.Fatalf("existing issue should not fail with --new-from-rev:\n%s", res[0].Output)
	}
	// Control: the full run sees the existing issue.
	c, _ = findCheck(Plan(root, ModeFull, nil, map[string]bool{"golangci-lint": true}), "golangci-lint")
	if r := Run(context.Background(), root, []Check{c})[0]; r.Status() != "FAIL" || !strings.Contains(r.Output, "errcheck") {
		t.Fatalf("full golangci-lint = %s\n%s", r.Status(), r.Output)
	}
}

func TestTLSAddedLinesOnly(t *testing.T) {
	root := newRepo(t)
	writeFile(t, root, "old.go", "package x\n\nvar c = tls.Config{InsecureSkipVerify: true}\n") // baton:allow-tls
	commitAll(t, root)
	tlsFast := func() Result {
		c, ok := findCheck(Plan(root, ModeFast, nil, nil), "tls")
		if !ok {
			t.Fatal("no tls check")
		}
		return Run(context.Background(), root, []Check{c})[0]
	}
	// Existing insecure line, unrelated staged change: not flagged.
	writeFile(t, root, "old.go", "package x\n\n// comment\nvar c = tls.Config{InsecureSkipVerify: true}\n") // baton:allow-tls
	runGit(t, root, "add", "old.go")
	if r := tlsFast(); r.Status() != "ok" {
		t.Fatalf("existing line flagged: %s", r.Output)
	}
	// Allow comment honoured.
	writeFile(t, root, "py/a.py", "requests.get(u, verify=False)  # baton:allow-tls\n")
	runGit(t, root, "add", "py")
	if r := tlsFast(); r.Status() != "ok" {
		t.Fatalf("allowed line flagged: %s", r.Output)
	}
	// Prose files (standards docs name the patterns) are not scanned.
	writeFile(t, root, "AGENTS.md", "- TLS verification is never disabled (`InsecureSkipVerify: true`, `verify=False`)\n") // baton:allow-tls
	runGit(t, root, "add", "AGENTS.md")
	if r := tlsFast(); r.Status() != "ok" {
		t.Fatalf("markdown flagged: %s", r.Output)
	}
	// New insecure lines are flagged with file and line, and block.
	tests := []struct{ file, line string }{
		{"js/a.js", "const agent = new https.Agent({ rejectUnauthorized: false })"},              // baton:allow-tls
		{"ps/a.ps1", "Invoke-WebRequest $u -SkipCertificateCheck"},                               // baton:allow-tls
		{"py/b.py", "ctx = ssl._create_unverified_context()"},                                    // baton:allow-tls
		{"env.sh", "export NODE_TLS_REJECT_UNAUTHORIZED=0"},                                      // baton:allow-tls
		{"ps/b.ps1", "[Net.ServicePointManager]::ServerCertificateValidationCallback = {$true}"}, // baton:allow-tls
		{"py/c.py", "ctx.verify_mode = ssl.CERT_NONE"},                                           // baton:allow-tls
	}
	for _, tt := range tests {
		writeFile(t, root, tt.file, "first\n"+tt.line+"\n")
		runGit(t, root, "add", tt.file)
		r := tlsFast()
		if r.Status() != "FAIL" || !strings.Contains(r.Output, tt.file+":2:") {
			t.Fatalf("%s: status %s output %q", tt.file, r.Status(), r.Output)
		}
		runGit(t, root, "reset", "-q", "--", tt.file)
		_ = os.Remove(filepath.Join(root, tt.file))
	}
	// Full mode scans every tracked file, so the old line is found.
	c, _ := findCheck(Plan(root, ModeFull, nil, nil), "tls")
	if r := Run(context.Background(), root, []Check{c})[0]; r.Status() != "FAIL" || !strings.Contains(r.Output, "old.go:4:") {
		t.Fatalf("full tls: %s %q", r.Status(), r.Output)
	}
}

func TestWarnDoesNotBlock(t *testing.T) {
	root := t.TempDir()
	tests := []struct {
		name     string
		checks   []Check
		statuses []string
		exit     int
	}{
		{"warn", []Check{{Name: "lint", Cmd: []string{"false"}}, {Name: "after", Cmd: []string{"true"}}}, []string{"warn", "ok"}, 0},
		{"blocking stops", []Check{{Name: "lint", Cmd: []string{"false"}, Blocking: true}, {Name: "after", Cmd: []string{"true"}}}, []string{"FAIL", "skip"}, 1},
		{"ok", []Check{{Name: "lint", Cmd: []string{"true"}, Blocking: true}}, []string{"ok"}, 0},
		{"fail on output", []Check{{Name: "fmt", Cmd: []string{"echo", "x.go"}, FailOnOutput: true, Blocking: true}}, []string{"FAIL"}, 1},
		{"ok exit code", []Check{{Name: "pytest", Cmd: []string{"sh", "-c", "exit 5"}, OKExit: []int{5}, Blocking: true}}, []string{"ok"}, 0},
		{"preset skip", []Check{{Name: "pytest", Skip: "no mapped tests", Blocking: true}}, []string{"skip"}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := Run(context.Background(), root, tt.checks)
			var got []string
			for _, r := range res {
				got = append(got, r.Status())
			}
			if !slices.Equal(got, tt.statuses) {
				t.Fatalf("statuses = %v, want %v", got, tt.statuses)
			}
			if ExitCode(res) != tt.exit {
				t.Fatalf("exit = %d, want %d", ExitCode(res), tt.exit)
			}
		})
	}
	// Policy: only listed checks block; security checks always block.
	repo := newRepo(t)
	writeFile(t, repo, "a.sh", "#!/bin/sh\necho $1\n")
	checks := Plan(repo, ModeFast, []string{"a.sh"}, map[string]bool{"gitleaks": false, "tls": false})
	for _, c := range checks {
		want := c.Name == "gitleaks" || c.Name == "tls"
		if c.Blocking != want {
			t.Errorf("%s blocking = %v, want %v", c.Name, c.Blocking, want)
		}
	}
	checks = Plan(repo, ModeFast, []string{"a.sh"}, map[string]bool{"shellcheck": true})
	if c, _ := findCheck(checks, "shellcheck"); !c.Blocking {
		t.Error("policy shellcheck=true not applied")
	}
}

func TestMissingToolSkipped(t *testing.T) {
	root := newRepo(t)
	writeFile(t, root, "a.ps1", "Write-Output 1\n")
	writeFile(t, root, "web/package.json", "{}")
	writeFile(t, root, "web/src/a.ts", "export const a = 1\n")
	writeFile(t, root, "web/tsconfig.json", "{}")
	checks := Plan(root, ModeFast, []string{"a.ps1", "web/src/a.ts"}, map[string]bool{"psscriptanalyzer": true, "eslint": true, "tsc": true})
	var run []Check
	for _, c := range checks {
		if c.Name != "gitleaks" && c.Name != "tls" {
			run = append(run, c)
		}
	}
	if got := names(run); !slices.Equal(got, []string{"tsc", "eslint", "psscriptanalyzer"}) {
		t.Fatalf("plan = %v", got)
	}
	empty := t.TempDir()
	t.Setenv("PATH", empty) // no pwsh, no npx
	res := Run(context.Background(), root, append(run, Check{Name: "tool", Cmd: []string{"no-such-tool-xyz"}, Needs: "no-such-tool-xyz", Blocking: true}))
	wantMissing := []string{"tsc", "eslint", "pwsh", "no-such-tool-xyz"}
	for i, r := range res {
		if !r.Skipped || r.Missing != wantMissing[i] {
			t.Errorf("%s: skipped=%v missing=%q, want %q", r.Check, r.Skipped, r.Missing, wantMissing[i])
		}
		if r.Dir != "" && r.Dir != "web" {
			t.Errorf("%s dir = %q", r.Check, r.Dir)
		}
	}
	if ExitCode(res) != 0 {
		t.Fatal("missing tool blocked")
	}
	// A tool that exits 127 for a missing component reports that component.
	t.Setenv("PATH", os.Getenv("PATH")+":/bin:/usr/bin")
	r := Run(context.Background(), root, []Check{{Name: "mod", Cmd: []string{"sh", "-c", "exit 127"}, NeedsModule: "PSScriptAnalyzer", Blocking: true}})[0]
	if !r.Skipped || r.Missing != "PSScriptAnalyzer" {
		t.Fatalf("module missing: %+v", r)
	}
}

func TestPlanPythonMappedTests(t *testing.T) {
	root := newRepo(t)
	writeFile(t, root, "pyproject.toml", "[project]\nname='x'\n")
	writeFile(t, root, "pkg/foo.py", "x = 1\n")
	writeFile(t, root, "pkg/bar.py", "y = 1\n")
	writeFile(t, root, "tests/test_foo.py", "def test_x(): pass\n")
	writeFile(t, root, "tests/other_test.py", "def test_y(): pass\n")
	tests := []struct {
		staged []string
		cmd    []string
		skip   string
	}{
		{[]string{"pkg/foo.py"}, []string{"pytest", "-x", "-q", "tests/test_foo.py"}, ""},
		{[]string{"tests/other_test.py", "pkg/foo.py"}, []string{"pytest", "-x", "-q", "tests/other_test.py", "tests/test_foo.py"}, ""},
		{[]string{"pkg/bar.py"}, nil, "no mapped tests"},
	}
	for _, tt := range tests {
		checks := Plan(root, ModeFast, tt.staged, nil)
		c, ok := findCheck(checks, "pytest")
		if !ok {
			t.Fatalf("%v: no pytest check in %v", tt.staged, names(checks))
		}
		if !slices.Equal(c.Cmd, tt.cmd) || c.Skip != tt.skip {
			t.Errorf("%v: cmd=%v skip=%q", tt.staged, c.Cmd, c.Skip)
		}
		r, _ := findCheck(checks, "ruff")
		if want := append([]string{"ruff", "check", "--output-format=concise"}, tt.staged...); !slices.Equal(r.Cmd, want) {
			t.Errorf("ruff cmd = %v", r.Cmd)
		}
	}
}

func TestRepoConfigOverride(t *testing.T) {
	root := newRepo(t)
	writeFile(t, root, "go.mod", "module x\n")
	writeFile(t, root, ".baton.toml", "[check]\nfast = [[\"make\", \"lint\"], [\"echo\", \"hi\"]]\nfull = [[\"make\", \"check\"]]\n")
	cfg, err := LoadRepoConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Check.Fast) != 2 || len(cfg.Check.Full) != 1 {
		t.Fatalf("config = %+v", cfg)
	}
	fast := Plan(root, ModeFast, []string{"a.go"}, map[string]bool{"echo hi": true})
	if got := names(fast); !slices.Equal(got, []string{"gitleaks", "tls", "make lint", "echo hi"}) {
		t.Fatalf("fast = %v", got)
	}
	if c, _ := findCheck(fast, "echo hi"); !c.Blocking || c.Needs != "echo" || !slices.Equal(c.Cmd, []string{"echo", "hi"}) {
		t.Fatalf("echo hi = %+v", c)
	}
	if got := names(Plan(root, ModeFull, nil, nil)); !slices.Equal(got, []string{"gitleaks", "tls", "make check"}) {
		t.Fatalf("full = %v", got)
	}
	// Missing file: zero config. Broken file: a warn-only check reports it.
	if cfg, err := LoadRepoConfig(t.TempDir()); err != nil || len(cfg.Check.Fast) != 0 {
		t.Fatalf("missing config: %+v %v", cfg, err)
	}
	writeFile(t, root, ".baton.toml", "[check\n")
	if _, err := LoadRepoConfig(root); err == nil {
		t.Fatal("broken config parsed")
	}
	checks := Plan(root, ModeFast, nil, nil)
	c, ok := findCheck(checks, "baton.toml")
	if !ok || c.Blocking {
		t.Fatalf("broken config check = %v %+v", names(checks), c)
	}
	if r := Run(context.Background(), root, []Check{c})[0]; r.Status() != "warn" {
		t.Fatalf("broken config status = %s", r.Status())
	}
}

func TestFormat(t *testing.T) {
	res := []Result{
		{Check: "gofmt", OK: true},
		{Check: "eslint", Dir: "web", Output: "a.ts: 2 problems\nmore"},
		{Check: "tls", Blocking: true, Output: "x.go:3: TLS verification disabled"},
		{Check: "psscriptanalyzer", Skipped: true, Missing: "pwsh", Output: "pwsh not installed"},
	}
	got := Format(res)
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("Format lines = %d:\n%s", len(lines), got)
	}
	for i, prefix := range []string{"ok   gofmt", "warn eslint (web)", "FAIL tls", "skip psscriptanalyzer"} {
		if !strings.HasPrefix(lines[i], prefix) {
			t.Errorf("line %d = %q, want prefix %q", i, lines[i], prefix)
		}
	}
	if !strings.Contains(lines[1], "a.ts: 2 problems") || strings.Contains(lines[1], "more") {
		t.Errorf("warn line = %q", lines[1])
	}
	d := Details(res)
	if !strings.Contains(d, "x.go:3") || !strings.Contains(d, "more") || strings.Contains(d, "pwsh not installed") {
		t.Errorf("Details = %q", d)
	}
}

func TestTail(t *testing.T) {
	var b strings.Builder
	for i := range 100 {
		b.WriteString(strings.Repeat("x", i%3) + "\n")
	}
	if got := strings.Count(tail(b.String(), 40), "\n"); got > 40 {
		t.Fatalf("tail kept %d lines", got)
	}
	if tail("a\nb\n", 40) != "a\nb" {
		t.Fatalf("tail short = %q", tail("a\nb\n", 40))
	}
}

func TestTimeout(t *testing.T) {
	r := Run(context.Background(), t.TempDir(), []Check{{Name: "slow", Cmd: []string{"sleep", "5"}, Timeout: 100e6, Blocking: true}})[0]
	if r.Status() != "FAIL" || !strings.Contains(r.Output, "timed out") {
		t.Fatalf("timeout result = %+v", r)
	}
	if r.Dur.Seconds() > 4 || r.Dur <= 0 {
		t.Fatalf("timeout took %v", r.Dur)
	}
}

// The gate's own sources must pass the full TLS scan (baton checks itself).
func TestTLSPatternsSelfClean(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		for i, line := range strings.Split(readFile(t, f), "\n") {
			if tlsMatch(line) {
				t.Errorf("%s:%d flagged by the TLS check; add %s", f, i+1, tlsAllow)
			}
		}
	}
}

func TestExecuteEnvKeepsIndexOnlyForGitleaks(t *testing.T) {
	t.Setenv("GIT_INDEX_FILE", ".git/index")
	dir := t.TempDir()
	for name, want := range map[string]string{"gitleaks": ".git/index", "go-test": ""} {
		out, _, err := execute(context.Background(), dir, Check{Name: name, Cmd: []string{"/bin/sh", "-c", "printf %s \"$GIT_INDEX_FILE\""}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if out != want {
			t.Errorf("%s: GIT_INDEX_FILE=%q, want %q", name, out, want)
		}
	}
}

func TestRunEnvIsTheBaseEnvironment(t *testing.T) {
	t.Setenv("BATON_TEST_OUTER", "outer")
	env := []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=remote.origin.pushurl",
		"GIT_CONFIG_VALUE_0=disabled://", "GIT_DIR=/elsewhere"}
	script := `printf '%s|%s|%s|%s' "$GIT_CONFIG_VALUE_0" "$BATON_TEST_OUTER" "$GIT_DIR" "$EXTRA"`
	checks := []Check{
		{Name: "env", Cmd: []string{"/bin/sh", "-c", script}, Env: []string{"EXTRA=x"}},
		{Name: "gitleaks", Cmd: []string{"/bin/sh", "-c", script}},
	}
	res := RunEnv(context.Background(), t.TempDir(), checks, env)
	want := []string{
		"disabled://|||x",          // env replaces os.Environ(); repo-local git vars removed
		"disabled://||/elsewhere|", // gitleaks keeps git's variables
	}
	for i, r := range res {
		if r.Output != want[i] {
			t.Errorf("%s output = %q, want %q", r.Check, r.Output, want[i])
		}
	}
	if env[len(env)-1] != "GIT_DIR=/elsewhere" || len(env) != 5 {
		t.Errorf("caller's env changed: %q", env)
	}
}

// Prepare sees every command before it starts (the runner puts the check
// into the run's cgroup with it), after the process group is set.
func TestCheckPrepare(t *testing.T) {
	var seen []string
	prep := func(cmd *exec.Cmd) {
		if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
			t.Error("Prepare ran before the process group was set")
		}
		seen = append(seen, cmd.Args[len(cmd.Args)-1])
		cmd.Env = append(cmd.Env, "PREPARED=yes")
	}
	checks := []Check{{Name: "env", Cmd: []string{"/bin/sh", "-c", `printf %s "$PREPARED"`}, Prepare: prep}}
	res := RunEnv(context.Background(), t.TempDir(), checks, []string{"PATH=" + os.Getenv("PATH")})
	if len(seen) != 1 || res[0].Output != "yes" {
		t.Fatalf("prepare saw %q, output %q", seen, res[0].Output)
	}
}

// B2: PlanWith takes the repo configuration as text, so a worktree's own .baton.toml is not read.
func TestPlanWithBaseConfigIgnoresTheTree(t *testing.T) {
	root := newRepo(t)
	writeFile(t, root, "go.mod", "module x\n")
	writeFile(t, root, ".baton.toml", "[check]\nfull = [[\"true\"]]\n") // the agent's copy
	if got := names(Plan(root, ModeFull, nil, nil)); !slices.Equal(got, []string{"gitleaks", "tls", "true"}) {
		t.Fatalf("tree config: %v", got)
	}
	base := "[check]\nfull = [[\"make\", \"check\"]]\n"
	if got := names(PlanWith(root, ModeFull, nil, nil, &base)); !slices.Equal(got, []string{"gitleaks", "tls", "make check"}) {
		t.Fatalf("base config: %v", got)
	}
	none := ""
	got := names(PlanWith(root, ModeFull, nil, nil, &none))
	if slices.Contains(got, "true") || !slices.Contains(got, "go-vet") {
		t.Fatalf("no config on the base must give the default checks: %v", got)
	}
}
