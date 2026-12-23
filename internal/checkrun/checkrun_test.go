package checkrun

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"baton/internal/config"
	"baton/internal/gate"
	"baton/internal/gitenv/gitenvtest"
	"baton/internal/projects"
	"baton/internal/state"
)

func TestMain(m *testing.M) {
	gitenvtest.DropInjectedConfig()
	// Keep the developer's global git config (hooksPath, signing) out of the temp repos.
	_ = os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	_ = os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.Exit(m.Run())
}

// insecureLine is split so this file does not trip the TLS gate itself.
const insecureLine = "var c = tls.Config{Insecure" + "SkipVerify: true}\n"

func setup(t *testing.T) (*state.DB, config.Config, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := config.Default()
	cfg.Roots = []config.Root{{Path: filepath.Join(home, "work"), Profile: "work"}, {Path: filepath.Join(home, "personal"), Profile: "private"}}
	root := filepath.Join(home, "work", "alpha")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, root, "init", "-q")
	db, err := state.Open(cfg.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	found, err := projects.Discover(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := projects.Sync(db, found); err != nil {
		t.Fatal(err)
	}
	return db, cfg, root
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func stage(t *testing.T, root, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", name)
}

func status(results []gate.Result, check string) string {
	for _, r := range results {
		if r.Check == check {
			return r.Status()
		}
	}
	return ""
}

func TestRun(t *testing.T) {
	tests := []struct {
		name       string
		content    string
		useDB      bool
		wantTLS    string
		wantRows   bool
		wantEvent  string
		wantExitCd int
	}{
		{"insecure line fails and is recorded", "package x\n\n" + insecureLine, true, "FAIL", true, "fast check failed", 1},
		{"clean change passes", "package x\n", true, "ok", true, "fast check passed", 0},
		{"no state still runs", "package x\n\n" + insecureLine, false, "FAIL", false, "", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, cfg, root := setup(t)
			stage(t, root, "client.go", tt.content)
			var runDB *state.DB
			if tt.useDB {
				runDB = db
			}
			results, p, err := Run(context.Background(), runDB, cfg, root, gate.ModeFast)
			if err != nil {
				t.Fatal(err)
			}
			if got := status(results, "tls"); got != tt.wantTLS {
				t.Fatalf("tls status %q, want %q (%+v)", got, tt.wantTLS, results)
			}
			if code := gate.ExitCode(results); code != tt.wantExitCd {
				t.Errorf("exit code %d, want %d", code, tt.wantExitCd)
			}
			if tt.useDB != (p.Name == "alpha") {
				t.Errorf("project %+v", p)
			}
			var rows int
			if err := db.QueryRow(`SELECT count(*) FROM gate_runs`).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			want := 0
			if tt.wantRows {
				want = len(results)
			}
			if rows != want {
				t.Errorf("gate_runs rows %d for %d results, want recorded=%v", rows, len(results), tt.wantRows)
			}
			var ev string
			_ = db.QueryRow(`SELECT text FROM events WHERE kind = 'gate'`).Scan(&ev)
			if ev != tt.wantEvent {
				t.Errorf("gate event %q, want %q", ev, tt.wantEvent)
			}
		})
	}
}

func TestRunRejectsUnknownMode(t *testing.T) {
	db, cfg, root := setup(t)
	if _, _, err := Run(context.Background(), db, cfg, root, "quick"); err == nil {
		t.Fatal("want error for unknown mode")
	}
}

func TestLoadPolicyAndMissing(t *testing.T) {
	db, _, root := setup(t)
	p, ok := projects.ForPath(db, root)
	if !ok {
		t.Fatal("project not registered")
	}
	if _, err := db.Exec(`INSERT INTO gate_policy (project_id, check_name, blocking) VALUES (?, 'ruff', 1), (?, 'eslint', 0)`, p.ID, p.ID); err != nil {
		t.Fatal(err)
	}
	pol, err := LoadPolicy(db, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pol) != 2 || !pol["ruff"] || pol["eslint"] {
		t.Errorf("policy %v", pol)
	}
	got := Missing([]gate.Result{{Check: "a"}, {Check: "b", Missing: "ruff"}, {Check: "c", Missing: "shellcheck"}})
	if len(got) != 2 || got[0] != "ruff" || got[1] != "shellcheck" {
		t.Errorf("missing %v", got)
	}
}

func TestRunInWorktreeUsesProject(t *testing.T) {
	db, cfg, root := setup(t)
	p, ok := projects.ForPath(db, root)
	if !ok {
		t.Fatal("no project")
	}
	wt := filepath.Join(cfg.DataDir, "worktrees", p.ID, "T-1")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, wt, "init", "-q")
	if _, err := db.Exec(`INSERT INTO worktrees (path, project_id, item_id, run_id) VALUES (?,?,?,?)`, wt, p.ID, "T-1", "r-1"); err != nil {
		t.Fatal(err)
	}
	_, got, err := Run(context.Background(), db, cfg, wt, "full")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != p.ID {
		t.Fatalf("worktree run attributed to %q, want %q", got.ID, p.ID)
	}
}

// TestInputsCarryPolicyAndBaselines: what Baton sends the runner (policy and
// baselines from its state) plans the same checks as a run with the DB.
func TestInputsCarryPolicyAndBaselines(t *testing.T) {
	db, cfg, root := setup(t)
	p, ok := projects.ForPath(db, root)
	if !ok {
		t.Fatal("no project")
	}
	if _, err := db.Exec(`INSERT INTO gate_policy (project_id, check_name, blocking) VALUES (?, 'shellcheck', 1)`, p.ID); err != nil {
		t.Fatal(err)
	}
	bdir := filepath.Join(cfg.DataDir, "baselines", p.ID)
	if err := os.MkdirAll(bdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bdir, "shellcheck.txt"), []byte("a.sh:SC2086:old finding\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stage(t, root, "a.sh", "#!/bin/sh\necho $1\n")
	in, err := LoadInputs(db, cfg, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !in.Policy["shellcheck"] || len(in.Baselines["shellcheck"]) != 1 || in.Baselines["shellcheck"][0] != "a.sh:SC2086:old finding" {
		t.Fatalf("inputs = %+v", in)
	}
	// A copy of the tree elsewhere (the runner's clone): same plan, no DB.
	checks := Plan(root, gate.ModeFull, nil, in)
	var sc *gate.Check
	for i := range checks {
		if checks[i].Name == "shellcheck" {
			sc = &checks[i]
		}
	}
	if sc == nil || !sc.Blocking || !sc.Baseline["a.sh:SC2086:old finding"] {
		t.Fatalf("shellcheck check = %+v (all %+v)", sc, checks)
	}
	results := RunInputs(context.Background(), root, gate.ModeFull, in, nil)
	if len(results) == 0 {
		t.Fatal("no results")
	}
	var rows int
	_ = db.QueryRow(`SELECT count(*) FROM gate_runs`).Scan(&rows)
	if rows != 0 {
		t.Fatal("RunInputs recorded rows; only Record may")
	}
	Record(db, p.ID, gate.ModeFull, results)
	_ = db.QueryRow(`SELECT count(*) FROM gate_runs`).Scan(&rows)
	if rows != len(results) {
		t.Fatalf("Record wrote %d rows for %d results", rows, len(results))
	}
}

// B2: the runner's gate runs the base commit's .baton.toml (Inputs.BaseConfig), not the worktree's.
func TestPlanUsesTheBaseConfigNotTheWorktrees(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".baton.toml"), []byte("[check]\nfull = [[\"true\"]]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	has := func(checks []gate.Check, name string) bool {
		for _, c := range checks {
			if c.Name == name {
				return true
			}
		}
		return false
	}
	if !has(Plan(root, gate.ModeFull, nil, Inputs{}), "true") {
		t.Fatal("without a base config the tree's file applies (the local role)")
	}
	base := "[check]\nfull = [[\"make\", \"check\"]]\n"
	got := Plan(root, gate.ModeFull, nil, Inputs{BaseConfig: &base})
	if has(got, "true") || !has(got, "make check") {
		t.Fatalf("the agent's .baton.toml decided the gate: %v", got)
	}
}

// T-69: a run's gate against its base passes over a TLS bypass that was there before, reports it as
// pre-existing, and still fails on one the run adds; the base travels in Inputs (the runner's gate).
func TestRunBaseAndInputsBase(t *testing.T) {
	db, cfg, root := setup(t)
	git(t, root, "config", "user.email", "t@example.com")
	git(t, root, "config", "user.name", "T")
	stage(t, root, "old.go", "package x\n\n"+insecureLine)
	git(t, root, "commit", "-q", "--no-verify", "-m", "base")
	out, err := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	base := string(out[:40])
	stage(t, root, "new.txt", "hello\n")
	git(t, root, "commit", "-q", "--no-verify", "-m", "work")
	only := func(rs []gate.Result, name string) gate.Result {
		for _, r := range rs {
			if r.Check == name {
				return r
			}
		}
		t.Fatalf("no %s result", name)
		return gate.Result{}
	}
	rs, _, err := RunBase(context.Background(), db, cfg, root, base, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := only(rs, "tls"); r.Status() != "ok" {
		t.Fatalf("tls against base: %s %q", r.Status(), r.Output)
	}
	if r := only(rs, "tls-existing"); !r.PreExisting || r.Status() != "warn" {
		t.Fatalf("tls-existing: %+v", r)
	}
	rs = RunInputs(context.Background(), root, gate.ModeFull, Inputs{Base: base}, nil)
	if r := only(rs, "tls-existing"); !r.PreExisting {
		t.Fatalf("Inputs.Base: %+v", r)
	}
	stage(t, root, "added.go", "package x\n\n"+insecureLine)
	git(t, root, "commit", "-q", "--no-verify", "-m", "more")
	rs, _, _ = RunBase(context.Background(), db, cfg, root, base, "", nil, nil)
	if r := only(rs, "tls"); r.Status() != "FAIL" {
		t.Fatalf("a bypass the run added: %s", r.Status())
	}
}
