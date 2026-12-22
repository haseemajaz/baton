package gate

import (
	"context"
	"crypto/rand"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeToken is a GitHub token shape gitleaks flags, random so no allowlist knows it.
func fakeToken(t *testing.T) string {
	t.Helper()
	const alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 36)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	for i := range b {
		b[i] = alnum[int(b[i])%len(alnum)]
	}
	return "ghp_" + string(b)
}

func result(t *testing.T, rs []Result, name string) Result {
	t.Helper()
	for _, r := range rs {
		if r.Check == name {
			return r
		}
	}
	t.Fatalf("no result %q in %v", name, rs)
	return Result{}
}

// baseChecks are the checks of a full plan against base, keeping only the named ones.
func baseChecks(root, base string, keep ...string) []Check {
	var out []Check
	for _, c := range PlanBase(root, ModeFull, nil, nil, nil, base, "") {
		for _, k := range keep {
			if c.Name == k {
				out = append(out, c)
			}
		}
	}
	return out
}

// T-69: against the run's base, the gate blocks only what the run's commits introduced. A secret or a
// TLS bypass that was already there is a warning marked pre-existing, never a failure.
func TestGateAgainstBaseBlocksOnlyNewFindings(t *testing.T) {
	needBin(t, "gitleaks")
	root := newRepo(t)
	writeFile(t, root, "cfg.txt", "token = \""+fakeToken(t)+"\"\n")
	writeFile(t, root, "client.go", "package x\n\nvar c = tls.Config{InsecureSkipVerify: true}\n") // baton:allow-tls
	commitAll(t, root)
	base := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	// The run's work: unrelated, and it moves the old bypass down a line (line numbers do not matter).
	writeFile(t, root, "client.go", "package x\n\n// a comment\nvar c = tls.Config{InsecureSkipVerify: true}\n") // baton:allow-tls
	writeFile(t, root, "new.txt", "hello\n")
	commitAll(t, root)

	rs := Run(context.Background(), root, baseChecks(root, base, "gitleaks", "gitleaks-existing", "tls", "tls-existing"))
	if ExitCode(rs) != 0 {
		t.Fatalf("pre-existing findings block:\n%s%s", Format(rs), Details(rs))
	}
	for _, name := range []string{"gitleaks", "tls"} {
		if r := result(t, rs, name); r.Status() != "ok" {
			t.Errorf("%s: %s %q", name, r.Status(), r.Output)
		}
		r := result(t, rs, name+"-existing")
		if r.Status() != "warn" || !r.PreExisting {
			t.Errorf("%s-existing: status %s pre-existing %v output %q", name, r.Status(), r.PreExisting, r.Output)
		}
	}
	if r := result(t, rs, "tls-existing"); !strings.Contains(r.Output, "client.go:4:") {
		t.Errorf("tls-existing names the line: %q", r.Output)
	}

	// New findings in the run's commits block, both of them.
	writeFile(t, root, "more.txt", "key = \""+fakeToken(t)+"\"\n")
	writeFile(t, root, "py/a.py", "requests.get(u, verify=False)\n") // baton:allow-tls
	commitAll(t, root)
	rs = Run(context.Background(), root, baseChecks(root, base, "gitleaks", "tls"))
	if r := result(t, rs, "gitleaks"); r.Status() != "FAIL" {
		t.Errorf("a new secret: gitleaks %s %q", r.Status(), r.Output)
	}
	rs = Run(context.Background(), root, baseChecks(root, base, "tls"))
	if r := result(t, rs, "tls"); r.Status() != "FAIL" || !strings.Contains(r.Output, "py/a.py:1:") || strings.Contains(r.Output, "client.go") {
		t.Errorf("a new bypass: tls %s %q", r.Status(), r.Output)
	}
}

// A base that is not a commit of the repo is no excuse: the gate falls back to blocking on every
// finding, as without a base.
func TestGateAgainstUnknownBaseFailsClosed(t *testing.T) {
	root := newRepo(t)
	writeFile(t, root, "client.go", "package x\n\nvar c = tls.Config{InsecureSkipVerify: true}\n") // baton:allow-tls
	commitAll(t, root)
	checks := baseChecks(root, "0123456789abcdef0123456789abcdef01234567", "tls", "tls-existing")
	if len(checks) != 1 {
		t.Fatalf("checks = %v, want the plain tls check only", names(checks))
	}
	if r := Run(context.Background(), root, checks)[0]; r.Status() != "FAIL" {
		t.Fatalf("tls = %s", r.Status())
	}
}

// golangci-lint gets --new-from-rev=<base>; a linter with a findings format counts a finding in a
// file the run did not change as pre-existing (it was there before), one in a changed file as new.
func TestGateAgainstBaseLinters(t *testing.T) {
	root := newRepo(t)
	writeFile(t, root, "go.mod", "module x\n\ngo 1.22\n")
	writeFile(t, root, "a.go", "package x\n")
	writeFile(t, root, "old.sh", "echo $1\n")
	commitAll(t, root)
	base := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	writeFile(t, root, "new.sh", "echo ok\n")
	commitAll(t, root)
	plan := PlanBase(root, ModeFull, nil, map[string]bool{"shellcheck": true}, nil, base, "")
	lint, ok := findCheck(plan, "golangci-lint")
	if !ok || !strings.Contains(strings.Join(lint.Cmd, " "), "--new-from-rev="+base) {
		t.Fatalf("golangci-lint = %v", lint.Cmd)
	}
	sc, ok := findCheck(plan, "shellcheck")
	if !ok || !sc.Changed["new.sh"] || sc.Changed["old.sh"] {
		t.Fatalf("shellcheck changed files = %v", sc.Changed)
	}
	// Run the filter on canned output (shellcheck may be missing here).
	r, _ := runOne(context.Background(), root, Check{Name: "fake", Blocking: true, Format: "shellcheck", Changed: sc.Changed,
		Cmd: []string{"sh", "-c", "echo 'old.sh:1:6: note: Double quote to prevent globbing. [SC2086]'; exit 1"}}, nil)
	if r.Status() != "warn" || !r.PreExisting {
		t.Fatalf("a finding in an unchanged file: %s pre-existing %v %q", r.Status(), r.PreExisting, r.Output)
	}
	r, _ = runOne(context.Background(), root, Check{Name: "fake", Blocking: true, Format: "shellcheck", Changed: sc.Changed,
		Cmd: []string{"sh", "-c", "echo 'new.sh:1:6: note: Double quote to prevent globbing. [SC2086]'; exit 1"}}, nil)
	if r.Status() != "FAIL" || r.PreExisting {
		t.Fatalf("a finding in a changed file: %s %q", r.Status(), r.Output)
	}
	// A warn-only check never files a fix task: pre-existing debt there is not news.
	r, _ = runOne(context.Background(), root, Check{Name: "fake", Format: "shellcheck", Changed: sc.Changed,
		Cmd: []string{"sh", "-c", "echo 'old.sh:1:6: note: Double quote to prevent globbing. [SC2086]'; exit 1"}}, nil)
	if r.Status() != "warn" || r.PreExisting {
		t.Fatalf("warn check: %s pre-existing %v", r.Status(), r.PreExisting)
	}
}

// Without a base (pre-commit hook, baton check by hand) nothing changes: no -existing checks.
func TestPlanWithoutBaseUnchanged(t *testing.T) {
	root := newRepo(t)
	writeFile(t, root, "a.txt", "x\n")
	commitAll(t, root)
	for _, c := range PlanBase(root, ModeFull, nil, nil, nil, "", "") {
		if strings.HasSuffix(c.Name, ExistingSuffix) || c.Changed != nil {
			t.Fatalf("check %s planned without a base", c.Name)
		}
	}
}

// An agent controls its clone: a replace ref that makes the base look like a commit holding the
// agent's own bypass must not turn that bypass into a pre-existing finding.
func TestGateAgainstBaseIgnoresReplaceRefs(t *testing.T) {
	root := newRepo(t)
	writeFile(t, root, "a.txt", "x\n")
	commitAll(t, root)
	base := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	writeFile(t, root, "client.go", "package x\n\nvar c = tls.Config{InsecureSkipVerify: true}\n") // baton:allow-tls
	commitAll(t, root)
	head := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	runGit(t, root, "replace", base, head)
	rs := Run(context.Background(), root, baseChecks(root, base, "tls", "tls-existing"))
	if r := result(t, rs, "tls"); r.Status() != "FAIL" {
		t.Fatalf("a replace ref hid a new bypass: tls %s %q", r.Status(), r.Output)
	}
	if r := result(t, rs, "tls-existing"); r.PreExisting {
		t.Fatalf("the new bypass counted as pre-existing: %q", r.Output)
	}
}

// gitleaks exits 0 having scanned nothing when git complains on stderr (a grafts file an agent wrote
// into its clone is enough): the gate fails instead.
func TestGitleaksFailsOnGitErrors(t *testing.T) {
	needBin(t, "gitleaks")
	root := newRepo(t)
	writeFile(t, root, "a.txt", "x\n")
	commitAll(t, root)
	base := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	writeFile(t, root, "cfg.txt", "token = \""+fakeToken(t)+"\"\n")
	commitAll(t, root)
	plain := Plan(root, ModeFull, nil, nil)
	since := baseChecks(root, base, "gitleaks")
	writeFile(t, root, ".git/info/grafts", strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))+"\n")
	for _, checks := range [][]Check{plain, since} {
		c, ok := findCheck(checks, "gitleaks")
		if !ok {
			t.Fatal("no gitleaks check")
		}
		if r := Run(context.Background(), root, []Check{c})[0]; r.Status() != "FAIL" {
			t.Fatalf("gitleaks with a grafts file: %s %q", r.Status(), r.Output)
		}
	}
}

// tipChecks is a full plan against base with the run branch's tip as Baton resolves it.
func tipChecks(root, base, tip string) []Check {
	return PlanBase(root, ModeFull, nil, nil, nil, base, tip)
}

// failed reports the names of the results that fail the gate.
func failed(rs []Result) []string {
	var out []string
	for _, r := range rs {
		if r.Status() == "FAIL" {
			out = append(out, r.Check)
		}
	}
	return out
}

// Review B1: an agent commits a secret and a bypass, then detaches HEAD at the base. The gate
// checks base..tip (the branch Baton takes), and fails because HEAD is not the tip.
func TestGateScansTheTipNotHead(t *testing.T) {
	needBin(t, "gitleaks")
	root := newRepo(t)
	writeFile(t, root, "a.txt", "x\n")
	commitAll(t, root)
	base := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	writeFile(t, root, "cfg.txt", "token = \""+fakeToken(t)+"\"\n")
	writeFile(t, root, "client.go", "package x\n\nvar c = tls.Config{InsecureSkipVerify: true}\n") // baton:allow-tls
	commitAll(t, root)
	tip := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	runGit(t, root, "checkout", "-q", "--detach", base)
	if rs := Run(context.Background(), root, tipChecks(root, base, tip)); !slices.Equal(failed(rs), []string{checkWorktree}) {
		t.Fatalf("HEAD at the base: failed %v", failed(rs))
	}
	// Baton's scans read base..tip of its own copy, not HEAD.
	rs := scanCopy(t, root, base, tip)
	mustFail(t, "HEAD at the base", rs, "gitleaks")
	if r := result(t, rs, "gitleaks-existing"); r.PreExisting {
		t.Errorf("the run's secret counted as pre-existing: %q", r.Output)
	}
}

// Review M1: a tracked file changed after the last commit fails the gate (the checks would read it).
func TestGateFailsOnADirtyWorktree(t *testing.T) {
	root := newRepo(t)
	writeFile(t, root, "a.txt", "x\n")
	commitAll(t, root)
	base := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	writeFile(t, root, "a.txt", "y\n")
	commitAll(t, root)
	tip := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	writeFile(t, root, "a.txt", "dirty\n")
	writeFile(t, root, "untracked.txt", "fine\n")
	rs := Run(context.Background(), root, tipChecks(root, base, tip))
	if r := result(t, rs, checkWorktree); r.Status() != "FAIL" || !strings.Contains(r.Output, "a.txt") {
		t.Fatalf("dirty worktree: %s %q", r.Status(), r.Output)
	}
	runGit(t, root, "checkout", "-q", "--", "a.txt")
	rs = Run(context.Background(), root, tipChecks(root, base, tip))
	if r := result(t, rs, checkWorktree); r.Status() != "ok" {
		t.Fatalf("clean worktree (an untracked file is fine): %s %q", r.Status(), r.Output)
	}
}

// Review B2: a second copy of a bypass line in a file that already had one is new.
func TestTLSDuplicateLineIsNew(t *testing.T) {
	root := newRepo(t)
	line := "\tInsecureSkipVerify: true," // baton:allow-tls
	writeFile(t, root, "c.go", "package x\n\nvar a = tls.Config{\n"+line+"\n}\n")
	commitAll(t, root)
	base := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	writeFile(t, root, "c.go", "package x\n\nvar a = tls.Config{\n"+line+"\n}\n\nvar b = tls.Config{\n"+line+"\n}\n")
	commitAll(t, root)
	rs := Run(context.Background(), root, baseChecks(root, base, "tls"))
	if r := result(t, rs, "tls"); r.Status() != "FAIL" || !strings.Contains(r.Output, "c.go:8:") || strings.Contains(r.Output, "c.go:4:") {
		t.Fatalf("duplicate bypass: tls %s %q", r.Status(), r.Output)
	}
	rs = Run(context.Background(), root, baseChecks(root, base, "tls-existing"))
	if r := result(t, rs, "tls-existing"); !strings.Contains(r.Output, "c.go:4:") || strings.Contains(r.Output, "c.go:8:") {
		t.Fatalf("the old line: %q", r.Output)
	}
}

// Review B3: a grafts file hiding the commit that added a secret, with git's deprecation hint
// switched off, hides nothing.
func TestGateIgnoresGrafts(t *testing.T) {
	needBin(t, "gitleaks")
	root := newRepo(t)
	writeFile(t, root, "a.txt", "x\n")
	commitAll(t, root)
	base := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	writeFile(t, root, "cfg.txt", "token = \""+fakeToken(t)+"\"\n")
	commitAll(t, root)
	runGit(t, root, "rm", "-q", "cfg.txt")
	commitAll(t, root)
	tip := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	writeFile(t, root, ".git/info/grafts", tip+" "+base+"\n")
	runGit(t, root, "config", "advice.graftFileDeprecated", "false")
	mustFail(t, "grafts in Baton's repository", SecurityScan(context.Background(), root, base, tip), "gitleaks")
	mustFail(t, "grafts in the agent's clone (its copy fails)", scanCopy(t, root, base, tip), "")
}

// Review m1: what a merge commit's resolution adds is scanned.
func TestGateScansMergeResolutions(t *testing.T) {
	needBin(t, "gitleaks")
	root := newRepo(t)
	writeFile(t, root, "a.txt", "x\n")
	commitAll(t, root)
	base := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	runGit(t, root, "checkout", "-q", "-b", "side")
	writeFile(t, root, "b.txt", "b\n")
	commitAll(t, root)
	runGit(t, root, "checkout", "-q", "-")
	writeFile(t, root, "c.txt", "c\n")
	commitAll(t, root)
	runGit(t, root, "merge", "-q", "--no-commit", "--no-ff", "side")
	writeFile(t, root, "evil.txt", "token = \""+fakeToken(t)+"\"\n")
	runGit(t, root, "add", "-A")
	runGit(t, root, "commit", "-q", "--no-verify", "-m", "merge")
	tip := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	mustFail(t, "an evil merge", scanCopy(t, root, base, tip), "gitleaks")
}

// Review m2: in base mode the run cannot add its own gate exceptions.
func TestGateBlocksNewExceptions(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"tls marker":      {"c.go": "package x\n\nvar c = tls.Config{InsecureSkipVerify: true} // baton:allow-tls\n"}, // baton:allow-tls
		"gitleaks marker": {"k.go": "package x\n\nconst k = \"x\" // gitleaks:allow\n"},                               // gitleaks:allow
		"gitleaksignore":  {".gitleaksignore": "abc:cfg.txt:generic-api-key:1\n"},
		"gitleaks config": {"sub/.gitleaks.toml": "[allowlist]\npaths = ['''.*''']\n"},
	} {
		t.Run(name, func(t *testing.T) {
			root := newRepo(t)
			writeFile(t, root, "README.md", "the marker baton:allow-tls is documented here\n") // baton:allow-tls
			commitAll(t, root)
			base := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
			for f, body := range files {
				writeFile(t, root, f, body)
			}
			commitAll(t, root)
			tip := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
			if r := result(t, scanCopy(t, root, base, tip), checkMarkers); r.Status() != "FAIL" {
				t.Fatalf("%s: %s %q", name, r.Status(), r.Output)
			}
		})
	}
	// A doc that names the marker is no exception.
	root := newRepo(t)
	writeFile(t, root, "a.txt", "x\n")
	commitAll(t, root)
	base := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	writeFile(t, root, "README.md", "use baton:allow-tls only with Alex's approval\n") // baton:allow-tls
	commitAll(t, root)
	tip := strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
	if r := result(t, scanCopy(t, root, base, tip), checkMarkers); r.Status() != "ok" {
		t.Fatalf("a doc mention: %s %q", r.Status(), r.Output)
	}
}

// Review m5: in a project below the repository root the base's copy of a file is found.
func TestTLSAgainstBaseInASubdirectory(t *testing.T) {
	repo := newRepo(t)
	writeFile(t, repo, "proj/c.go", "package x\n\nvar c = tls.Config{InsecureSkipVerify: true}\n") // baton:allow-tls
	commitAll(t, repo)
	base := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
	writeFile(t, repo, "proj/d.txt", "d\n")
	commitAll(t, repo)
	root := filepath.Join(repo, "proj")
	rs := Run(context.Background(), root, baseChecks(root, base, "tls", "tls-existing"))
	if r := result(t, rs, "tls"); r.Status() != "ok" {
		t.Fatalf("the old bypass counted as new in a subdirectory project: %q", r.Output)
	}
}
