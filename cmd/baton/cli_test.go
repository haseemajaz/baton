package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func newHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := filepath.Join(home, ".config", "baton")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "[[roots]]\npath = \"~/code/work\"\nprofile = \"work\"\n\n[[roots]]\npath = \"~/code/private\"\nprofile = \"private\"\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"code/work/alpha", "code/work/beta", "code/private/gamma"} {
		p := filepath.Join(home, d)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "init", "-q", p).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v %s", err, out)
		}
	}
	return home
}

func runOK(t *testing.T, args ...string) string {
	t.Helper()
	var b bytes.Buffer
	if code := run(args, &b); code != 0 {
		t.Fatalf("baton %v exited %d: %s", args, code, b.String())
	}
	return b.String()
}

func TestAddListMoveDecide(t *testing.T) {
	home := newHome(t)
	runOK(t, "scan")
	runOK(t, "track", "alpha")
	runOK(t, "add", "--project", "alpha", "--p", "2", "--tag", "quality", "Write tests")
	runOK(t, "add", "--project", "alpha", "--decision", "Pick a database")
	out := runOK(t, "list", "--project", "alpha")
	if !strings.Contains(out, "T-1") || !strings.Contains(out, "D-1") {
		t.Fatalf("list: %s", out)
	}
	runOK(t, "move", "T-1", "done", "--project", "alpha", "--note", "Evidence: go test ok")
	runOK(t, "decide", "D-1", "SQLite", "--project", "alpha")
	b, err := os.ReadFile(filepath.Join(home, "code/work/alpha/BACKLOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"T-1 Write tests p2 #quality  Evidence: go test ok", "D-1 Pick a database  Decision: SQLite"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %q:\n%s", want, b)
		}
	}
	if out := runOK(t, "list", "--decisions", "--project", "alpha"); strings.Contains(out, "D-1") {
		t.Errorf("answered decision still listed: %s", out)
	}
}

func TestListAcrossTrackedOnly(t *testing.T) {
	newHome(t)
	runOK(t, "scan")
	runOK(t, "track", "alpha")
	runOK(t, "add", "--project", "alpha", "a task")
	runOK(t, "add", "--project", "beta", "b task") // beta untracked but writable explicitly
	t.Chdir(t.TempDir())
	out := runOK(t, "list")
	if !strings.Contains(out, "a task") || strings.Contains(out, "b task") {
		t.Fatalf("list across tracked: %s", out)
	}
}

func TestTrackAllGit(t *testing.T) {
	newHome(t)
	runOK(t, "scan")
	out := runOK(t, "track", "--all-git")
	if strings.Count(out, "tracked") != 3 {
		t.Fatalf("track --all-git: %s", out)
	}
	if out := runOK(t, "projects", "--new"); strings.TrimSpace(out) != "" {
		t.Fatalf("still new: %s", out)
	}
}

func TestInitAndCheck(t *testing.T) {
	home := newHome(t)
	repo := filepath.Join(home, "code/work/alpha")
	out := runOK(t, "init", repo)
	if !strings.Contains(out, "pre-commit hook installed") || !strings.Contains(out, "tracked alpha") {
		t.Fatalf("init: %s", out)
	}
	if _, err := os.Stat(filepath.Join(repo, "BACKLOG.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git/hooks/pre-commit")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "x.go"), []byte("package x\nvar c = tls.Config{InsecureSkipVerify: true}\n"), 0o644); err != nil { // baton:allow-tls
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "add", "x.go").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	var b bytes.Buffer
	if code := run([]string{"check", "--staged", repo}, &b); code == 0 {
		t.Fatalf("insecure TLS not blocked:\n%s", b.String())
	}
	if !strings.Contains(b.String(), "FAIL") {
		t.Fatalf("no FAIL line:\n%s", b.String())
	}
}

func TestAuditProposeAccept(t *testing.T) {
	home := newHome(t)
	runOK(t, "scan")
	runOK(t, "track", "alpha")
	if err := os.WriteFile(filepath.Join(home, "code/work/alpha/main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := runOK(t, "audit", "--project", "alpha", "--dry-run"); !strings.Contains(out, "nothing saved") {
		t.Fatalf("dry run: %s", out)
	}
	if out := runOK(t, "proposals"); !strings.Contains(out, "0 open") {
		t.Fatalf("dry run saved proposals: %s", out)
	}
	runOK(t, "audit", "--project", "alpha")
	out := runOK(t, "proposals", "--project", "alpha")
	if !strings.Contains(out, "alpha") {
		t.Fatalf("proposals: %s", out)
	}
	id := strings.SplitN(out, "\t", 2)[0]
	if got := runOK(t, "accept", id); !strings.Contains(got, "accepted as ") {
		t.Fatalf("accept: %s", got)
	}
	b, _ := os.ReadFile(filepath.Join(home, "code/work/alpha/BACKLOG.md"))
	if !strings.Contains(string(b), "fp:") {
		t.Fatalf("backlog missing accepted item:\n%s", b)
	}
}

func TestShortID(t *testing.T) {
	if shortID("f08b3650-aa12") != "f08b3650" || shortID("abc") != "abc" {
		t.Fatal("shortID")
	}
}

// T-70: `baton check --inputs FILE` (the agent's baton-gate) runs the full gate with the inputs in FILE
// alone, with no Baton home at all: a bypass already at the base is pre-existing, a new one fails.
func TestCheckInputsNeedsNoState(t *testing.T) {
	t.Setenv("HOME", filepath.Join(t.TempDir(), "nobody")) // no config, no state: nothing to open
	repo := t.TempDir()
	gitRun := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=T", "-c", "user.email=t@example.invalid"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gitRun("init", "-q")
	bypass := "package x\nvar c = tls.Config{Insecure" + "SkipVerify: true}\n"
	if err := os.WriteFile(filepath.Join(repo, "old.go"), []byte(bypass), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", "-A")
	gitRun("commit", "-q", "--no-verify", "-m", "base")
	base := gitRun("rev-parse", "HEAD")
	inputs := filepath.Join(t.TempDir(), "gate.json")
	if err := os.WriteFile(inputs, []byte(`{"base":"`+base+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if code := run([]string{"check", "--inputs", inputs, repo}, &b); code != 0 || !strings.Contains(b.String(), "tls-existing") {
		t.Fatalf("pre-existing bypass: exit %d\n%s", code, b.String())
	}
	if err := os.WriteFile(filepath.Join(repo, "new.go"), []byte(bypass), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", "-A")
	gitRun("commit", "-q", "--no-verify", "-m", "work")
	b.Reset()
	if code := run([]string{"check", "--inputs", inputs, repo}, &b); code == 0 {
		t.Fatalf("a new bypass passed:\n%s", b.String())
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), ".local")); err == nil {
		t.Fatal("check --inputs created Baton state")
	}
}
