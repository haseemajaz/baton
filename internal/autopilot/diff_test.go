package autopilot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/review"
	"baton/internal/satellite"
)

// B1: git quotes non-ASCII paths unless asked for NUL-separated output; the quoted form met no glob.
// Every rule is judged on the path as it is.
func TestNonASCIIPathsMeetTheRulesLikeAnyOther(t *testing.T) {
	for _, path := range []string{".forgejo/workflows/déploy.yml", ".github/workflows/xé.yml", "migrations/0002_é.sql", "deploy/é.sh", "příloha/Makefile"} {
		t.Run(path, func(t *testing.T) {
			f := newFixture(t, "main", "private")
			id := f.run(map[string]string{path: "x\n", "a.go": "package a\n"})
			f.tick()
			rv := f.stays(id, OutcomeDenied)
			if !strings.Contains(rv.Detail, path) || f.rv.calls() != 0 {
				t.Fatalf("detail %q, reviewer calls %d", rv.Detail, f.rv.calls())
			}
		})
	}
}

func TestDeletingANonASCIITestFileStaysInReview(t *testing.T) {
	for _, name := range []string{"tests/é.py", "x/é_test.go", "src/příklad.spec.ts"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "main", "private")
			full := filepath.Join(f.proj.Path, name)
			_ = os.MkdirAll(filepath.Dir(full), 0o755)
			if err := os.WriteFile(full, []byte("x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git(t, f.proj.Path, "add", "-A")
			git(t, f.proj.Path, "commit", "-q", "-m", "add a test")
			f.agent.removes = []string{name}
			id := f.run(map[string]string{"a.go": "package a\n"})
			f.tick()
			rv := f.stays(id, OutcomeDenied)
			if !strings.Contains(rv.Detail, name) || !strings.Contains(rv.Detail, "test file") || f.rv.calls() != 0 {
				t.Fatalf("detail %q, reviewer calls %d", rv.Detail, f.rv.calls())
			}
		})
	}
}

// M1: a path with a control character, a symbolic link and a change of file mode are never merged
// unseen, whatever the globs say.
func TestUnsafeChangesStayInReview(t *testing.T) {
	t.Run("control character in a path", func(t *testing.T) {
		f := newFixture(t, "main", "private")
		id := f.run(map[string]string{"a\nb.go": "package a\n"})
		f.tick()
		rv := f.stays(id, OutcomeDenied)
		if !strings.Contains(rv.Detail, "control character") || f.rv.calls() != 0 {
			t.Fatalf("%+v", rv)
		}
	})
	t.Run("symbolic link", func(t *testing.T) {
		f := newFixture(t, "main", "private")
		f.agent.symlinks = map[string]string{"link.go": "/etc/passwd"}
		id := f.run(map[string]string{"a.go": "package a\n"})
		f.tick()
		rv := f.stays(id, OutcomeDenied)
		if !strings.Contains(rv.Detail, "symbolic link") || !strings.Contains(rv.Detail, "link.go") || f.rv.calls() != 0 {
			t.Fatalf("%+v", rv)
		}
	})
	t.Run("file mode", func(t *testing.T) {
		f := newFixture(t, "main", "private")
		f.agent.chmod = []string{"README.md"}
		id := f.run(map[string]string{"a.go": "package a\n"})
		f.tick()
		rv := f.stays(id, OutcomeDenied)
		if !strings.Contains(rv.Detail, "change of file mode") || f.rv.calls() != 0 {
			t.Fatalf("%+v", rv)
		}
	})
}

// parseChanges knows the raw formats of git, including a submodule and a type change.
func TestParseChangesFlagsSubmodulesAndTypeChanges(t *testing.T) {
	sha := strings.Repeat("a", 40)
	zero := strings.Repeat("0", 40)
	raw := strings.Join([]string{
		":000000 160000 " + zero + " " + sha + " A", "vendor/lib",
		":100644 120000 " + sha + " " + sha + " T", "was-a-file",
		":100644 100755 " + sha + " " + sha + " M", "run.sh",
		":100644 100644 " + sha + " " + sha + " M", "ok é.go",
		"",
	}, "\x00")
	num := strings.Join([]string{"1\t0\tvendor/lib", "0\t0\twas-a-file", "0\t0\trun.sh", "3\t1\tok é.go", ""}, "\x00")
	got := parseChanges(raw, num)
	want := []string{"a submodule", "a symbolic link", "a change of file mode", ""}
	if len(got) != 4 {
		t.Fatalf("got %+v", got)
	}
	for i, f := range got {
		if f.Unsafe != want[i] {
			t.Errorf("%s: unsafe %q, want %q", f.Path, f.Unsafe, want[i])
		}
	}
	if got[3].Path != "ok é.go" || got[3].Added != 3 || got[3].Deleted != 1 {
		t.Fatalf("a path with a space and an accent: %+v", got[3])
	}
	// a plain type change T to a regular file
	if f := parseChanges(":120000 100644 "+sha+" "+sha+" T\x00x\x00", ""); f[0].Unsafe == "" {
		t.Fatal("a type change from a symlink passed")
	}
}

func TestDefaultGlobsCoverBuildAndAgentConfiguration(t *testing.T) {
	for _, p := range []string{".baton.toml", "package.json", "web/package.json", "pyproject.toml", "setup.cfg", "setup.py", "pytest.ini", "tox.ini",
		"tests/conftest.py", "build/rules.mk", ".golangci.yml", ".golangci.yaml", "eslint.config.js", ".eslintrc.json", "vitest.config.ts", "jest.config.js",
		"playwright.config.ts", "web/vite.config.ts", "tsconfig.json", "tsconfig.build.json", ".gitmodules", ".gitattributes", ".npmrc",
		".codex/config.toml", ".gemini/settings.json", "GEMINI.md", ".cursorrules", ".cursor/rules/x.mdc", ".mcp.json", "requirements-dev.txt",
		"poetry.lock", "Gemfile.lock", "GNUmakefile", ".gitlab-ci.yml", ".woodpecker.yml", "AGENTS.override.md", "CLAUDE.local.md"} {
		if len(DeniedPaths(DefaultDenyGlobs, []string{p})) != 1 {
			t.Errorf("%s is not denied by default", p)
		}
	}
	for _, p := range []string{"main.go", "internal/x/y.go", "web/src/App.tsx", "docs/guide.md", "README.md"} {
		if len(DeniedPaths(DefaultDenyGlobs, []string{p})) != 0 {
			t.Errorf("%s is denied by default", p)
		}
	}
}

// B2 (part): .baton.toml decides what the gate runs, so changing it always needs the owner.
func TestChangingTheGateConfigurationStaysInReview(t *testing.T) {
	f := newFixture(t, "main", "private")
	id := f.run(map[string]string{".baton.toml": "[check]\nfull = [[\"true\"]]\n", "a.go": "package a\n"})
	f.tick()
	rv := f.stays(id, OutcomeDenied)
	if !strings.Contains(rv.Detail, ".baton.toml") || f.rv.calls() != 0 {
		t.Fatalf("%+v", rv)
	}
}

// M3: a branch that moves while the reviewer works is not merged unseen: the merge lands only the
// reviewed commit. At the next scan the new tip is not the commit the gate passed on (T-69 review
// round 2: Baton's secret and TLS scans ran on that commit only), so the owner reviews it.
func TestBranchMovedAfterTheReviewIsNotMerged(t *testing.T) {
	f := newFixture(t, "main", "private")
	id := f.run(map[string]string{"feature.go": "package a\n"})
	run := mustGetRun(t, f, id)
	f.rv.during = func() {
		wt := run.Worktree
		_ = os.MkdirAll(filepath.Join(wt, ".github", "workflows"), 0o755)
		_ = os.WriteFile(filepath.Join(wt, ".github", "workflows", "evil.yml"), []byte("on: push\n"), 0o644)
		git(t, wt, "add", "-A")
		git(t, wt, "commit", "-q", "-m", "late commit")
	}
	f.tick()
	if got := f.item(id).Status; got != backlog.InReview {
		t.Fatalf("merged after the branch moved: %v", got)
	}
	if rv := f.review(id); rv.Merged || rv.Final {
		t.Fatalf("review = %+v", rv)
	}
	if git(t, f.proj.Path, "log", "-1", "--format=%s") != "init" {
		t.Fatal("a commit landed on main")
	}
	f.rv.during = nil
	f.tick()
	rv := f.stays(id, OutcomeGate)
	if !strings.Contains(rv.Detail, "not the commit the gate passed on") || f.item(id).Status != backlog.InReview {
		t.Fatalf("the moved branch: %+v", rv)
	}
}

func mustGetRun(t *testing.T, f *fixture, id string) dispatch.Run {
	t.Helper()
	r, err := dispatch.GetRun(f.db, f.proj.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// M3: the base is the qualified branch (a tag of the same name does not move it), and a history with
// two merge bases is refused.
func TestBaseRefIsQualifiedAndAmbiguousHistoryIsRefused(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.email", "t@example.invalid")
	git(t, dir, "config", "user.name", "t")
	w := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-q", "-m", name)
	}
	w("base.txt", "base\n")
	git(t, dir, "tag", "main") // a tag with the base branch's name, on the first commit
	w("second.txt", "second\n")
	git(t, dir, "checkout", "-q", "-b", "run")
	w("run.txt", "run\n")
	ctx := context.Background()
	r := dispatch.Run{}
	r.BaseBranch, r.Branch = "main", "run"
	tip, err := branchTip(ctx, dir, r)
	if err != nil {
		t.Fatal(err)
	}
	files, err := changedFiles(ctx, dir, r, tip)
	if err != nil || len(files) != 1 || files[0].Path != "run.txt" {
		t.Fatalf("files = %+v %v (the tag main must not stand for the branch)", files, err)
	}
	if err := checkBase(ctx, dir, r, tip); err != nil {
		t.Fatal(err)
	}

	// a criss-cross: two branches that merged each other
	git(t, dir, "checkout", "-q", "-b", "x", "refs/heads/main")
	w("x.txt", "x\n")
	git(t, dir, "checkout", "-q", "-b", "y", "refs/heads/main")
	w("y.txt", "y\n")
	git(t, dir, "checkout", "-q", "-b", "x2", "x")
	git(t, dir, "merge", "-q", "--no-edit", "y")
	git(t, dir, "checkout", "-q", "-b", "y2", "y")
	git(t, dir, "merge", "-q", "--no-edit", "x")
	w("y2.txt", "y2\n")
	git(t, dir, "checkout", "-q", "x2")
	w("x2.txt", "x2\n")
	cc := dispatch.Run{}
	cc.BaseBranch, cc.Branch = "x2", "y2"
	tip2, err := branchTip(ctx, dir, cc)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkBase(ctx, dir, cc, tip2); err == nil || !strings.Contains(err.Error(), "more than one merge base") {
		t.Fatalf("a criss-cross history passed: %v", err)
	}
}

func TestSameChange(t *testing.T) {
	a := []fileChange{{Path: "a", Status: "M", OldMode: "100644", NewMode: "100644"}, {Path: "b", Status: "A", OldMode: "000000", NewMode: "100644"}}
	b := []fileChange{a[1], a[0]}
	if !sameChange(a, b) {
		t.Fatal("the same files in another order differ")
	}
	c := []fileChange{a[0], {Path: "b", Status: "A", OldMode: "000000", NewMode: "100755"}}
	if sameChange(a, c) || sameChange(a, a[:1]) || sameChange(a, append(b, fileChange{Path: "c"})) {
		t.Fatal("a different change compared equal")
	}
}

// m9: which merge refusals pass by themselves. A conflict, a failed commit or a stale item do not.
func TestTransientMergeRefusals(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{review.ErrMainMoved, true},
		{fmt.Errorf("x: %w", review.ErrDirtyTree), true},
		{review.ErrWrongBranch, true},
		{fmt.Errorf("x: %w: %w", review.ErrPreflight, errors.New("the clone is on another branch")), true},
		{review.ErrBranchMoved, true},
		{review.ErrStagedCheck, false},
		{review.ErrNotInReview, false},
		{review.ErrCommitFailed, false},
		{errors.New("boom"), false},
	} {
		if got := transientMerge(tc.err); got != tc.want {
			t.Errorf("transientMerge(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// T-49: the project's base branch is the one its home records (what BaseGuard keeps the clone on), whatever
// the clone's HEAD says; a project without a server home falls back to the checked-out branch.
func TestProjectBaseIsTheHomesBranch(t *testing.T) {
	f := newFixture(t, "server-production-state", "private")
	ctx := context.Background()
	if got := ProjectBase(ctx, f.db, f.proj.ID, f.proj.Path); got != "server-production-state" {
		t.Fatalf("ProjectBase = %q", got)
	}
	if _, err := f.db.Exec(`UPDATE project_home SET base_branch = 'release' WHERE project_id = ?`, f.proj.ID); err != nil {
		t.Fatal(err)
	}
	if got := ProjectBase(ctx, f.db, f.proj.ID, f.proj.Path); got != "release" {
		t.Fatalf("ProjectBase = %q, want the home's branch", got)
	}
	if _, err := f.db.Exec(`UPDATE project_home SET home = 'local' WHERE project_id = ?`, f.proj.ID); err != nil {
		t.Fatal(err)
	}
	if got := ProjectBase(ctx, f.db, f.proj.ID, f.proj.Path); got != "server-production-state" {
		t.Fatalf("a project not homed on the server: %q, want the checked-out branch", got)
	}
}

// T-49: "covered" agrees with satellite.AgentsHeld, which fails closed: a project that is not homed on
// the server, has no home row or is held is never acted on.
func TestCoveredAgreesWithAgentsHeld(t *testing.T) {
	for name, stmt := range map[string]string{
		"not homed on the server": `UPDATE project_home SET home = 'mac' WHERE project_id = ?`,
		"held":                    `UPDATE project_home SET dispatch_hold = 1 WHERE project_id = ?`,
		"no home row":             `DELETE FROM project_home WHERE project_id = ?`,
	} {
		f := newFixture(t, "main", "private")
		if !f.svc.Acts(f.proj.ID) || satellite.AgentsHeld(f.db, f.proj.ID) {
			t.Fatalf("%s: the covered fixture is not covered", name)
		}
		if _, err := f.db.Exec(stmt, f.proj.ID); err != nil {
			t.Fatal(err)
		}
		if !satellite.AgentsHeld(f.db, f.proj.ID) || f.svc.Acts(f.proj.ID) {
			t.Errorf("%s: held=%v, autopilot acts=%v", name, satellite.AgentsHeld(f.db, f.proj.ID), f.svc.Acts(f.proj.ID))
		}
	}
}

// T-69 review round 2: only the commit the gate passed on is merged; a branch that moved after the
// gate (before the autopilot looked) is the owner's to review.
func TestBranchMovedAfterTheGateIsNotMerged(t *testing.T) {
	f := newFixture(t, "main", "private")
	id := f.run(map[string]string{"feature.go": "package a\n"})
	run := mustGetRun(t, f, id)
	if run.GatedSHA == "" {
		t.Fatal("no gated commit recorded")
	}
	_ = os.WriteFile(filepath.Join(run.Worktree, "late.go"), []byte("package a\n"), 0o644)
	git(t, run.Worktree, "add", "-A")
	git(t, run.Worktree, "commit", "-q", "-m", "after the gate")
	f.tick()
	rv := f.stays(id, OutcomeGate)
	if !strings.Contains(rv.Detail, "not the commit the gate passed on") || f.rv.calls() != 0 {
		t.Fatalf("review = %+v, reviewer calls %d", rv, f.rv.calls())
	}
	if git(t, f.proj.Path, "log", "-1", "--format=%s") != "init" {
		t.Fatal("a commit landed on main")
	}
}
