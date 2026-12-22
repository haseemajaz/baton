package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/config"
	"baton/internal/projects"
)

// `baton demo` in a fresh HOME with no config, outside every root: the sample project appears
// tracked, its backlog is readable and editable through the CLI, and nothing needs a network,
// an agent or a vault.
func TestDemoCommand(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir()) // the demo reports the real path (macOS: /private/var)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	dir := filepath.Join(home, "somewhere", "sample")

	out := runOK(t, "demo", "--dir", dir)
	for _, want := range []string{"created the sample project in " + dir, `registered as "baton-demo"`, "starts no agent run"} {
		if !strings.Contains(out, want) {
			t.Errorf("demo output lacks %q:\n%s", want, out)
		}
	}
	if out := runOK(t, "projects", "--tracked"); !strings.Contains(out, "baton-demo") {
		t.Fatalf("projects --tracked: %s", out)
	}
	if out := runOK(t, "list", "--project", "baton-demo"); !strings.Contains(out, "D-3") || !strings.Contains(out, "T-4") {
		t.Fatalf("list: %s", out)
	}
	if out := runOK(t, "list", "--ready", "--project", "baton-demo"); strings.Contains(out, "@agent") {
		t.Fatalf("an agent item is ready: %s", out)
	}
	runOK(t, "move", "T-4", "doing", "--project", "baton-demo")
	b, _ := os.ReadFile(filepath.Join(dir, "BACKLOG.md"))
	if i, lo, hi := strings.Index(string(b), "T-4"), strings.Index(string(b), "## In progress"), strings.Index(string(b), "## In review"); i < lo || i > hi {
		t.Fatalf("T-4 not moved to In progress:\n%s", b)
	}

	// A second run keeps the folder and registers again without error.
	if out := runOK(t, "demo", "--dir", dir); !strings.Contains(out, "already in "+dir) {
		t.Errorf("second run: %s", out)
	}
	if b2, _ := os.ReadFile(filepath.Join(dir, "BACKLOG.md")); string(b2) != string(b) {
		t.Error("second run changed the backlog")
	}

	// Another folder that is not empty is refused and left alone.
	other := filepath.Join(home, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "keep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if code := run([]string{"demo", "--dir", other}, &buf); code == 0 {
		t.Errorf("a non-empty folder was accepted: %s", buf.String())
	}
	if _, err := os.Stat(filepath.Join(other, "keep.txt")); err != nil {
		t.Error("foreign file removed")
	}
}

// A new user's folder is outside the built-in roots: init says how to add one.
func TestInitOutsideRootsExplains(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := filepath.Join(home, "elsewhere", "hello")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	err := notUnderRoot(repo, []config.Root{{Path: "~/work-code", Profile: "x"}})
	for _, want := range []string{repo, "~/work-code", "[[roots]]", "config.toml"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message lacks %q: %v", want, err)
		}
	}
	var b bytes.Buffer
	if code := run([]string{"init", repo}, &b); code == 0 {
		t.Errorf("init outside a root succeeded: %s", b.String())
	}
}

// The demo is for the local role only; a server or a satellite refuses before anything is written.
func TestDemoRefusedOutsideTheLocalRole(t *testing.T) {
	for _, role := range []string{"server", "satellite"} {
		t.Run(role, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			writeUserConfig(t, "role = \""+role+"\"\n")
			dir := filepath.Join(home, "sample")
			var b bytes.Buffer
			if code := run([]string{"demo", "--dir", dir}, &b); code == 0 {
				t.Fatalf("demo ran in the %s role: %s", role, b.String())
			}
			if _, err := os.Stat(dir); err == nil {
				t.Error("the sample folder was created")
			}
			e, err := openEnv()
			if err != nil {
				t.Fatal(err)
			}
			defer e.close()
			if all, _ := projects.List(e.db, projects.Filter{}); len(all) != 0 {
				t.Errorf("a project was registered: %+v", all)
			}
		})
	}
	// An explicit role = "local" is fine.
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeUserConfig(t, "role = \"local\"\n")
	runOK(t, "demo", "--dir", filepath.Join(home, "sample"))
}

// Under a configured root the sample would be found twice; a project with the sample's name
// elsewhere is not replaced; an ignored sample stays ignored and the output says how to bring it back.
func TestDemoRefusalsAndIgnoredSample(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeUserConfig(t, "[[roots]]\npath = \"~/code\"\nprofile = \"private\"\n")
	var b bytes.Buffer
	if code := run([]string{"demo", "--dir", filepath.Join(home, "code", "baton-demo")}, &b); code == 0 {
		t.Fatalf("a folder under a root was accepted: %s", b.String())
	}
	if _, err := os.Stat(filepath.Join(home, "code", "baton-demo")); err == nil {
		t.Error("the folder under the root was created")
	}

	dir := filepath.Join(home, "elsewhere", "demo")
	runOK(t, "demo", "--dir", dir)
	var other bytes.Buffer
	if code := run([]string{"demo", "--dir", filepath.Join(home, "second")}, &other); code == 0 {
		t.Fatalf("a second sample was accepted: %s", other.String())
	}
	runOK(t, "ignore", "baton-demo")
	out := runOK(t, "demo", "--dir", dir)
	if !strings.Contains(out, "registered but ignored") || !strings.Contains(out, "baton track baton-demo") {
		t.Errorf("ignored hint missing: %s", out)
	}
	if out := runOK(t, "projects", "--ignored"); !strings.Contains(out, "baton-demo") {
		t.Errorf("the ignored sample was re-tracked: %s", out)
	}
}
