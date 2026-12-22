package main

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"baton/internal/breaker"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/egress"
	"baton/internal/settings"
)

// T-56: `baton drain on|off|status` is what deploy.sh drives: a script-friendly line and the number
// of runs still going.
func TestDrainCommand(t *testing.T) {
	newHome(t)
	runOK(t, "scan")
	if out := runOK(t, "drain", "status"); strings.TrimSpace(out) != "drain=off running=0" {
		t.Fatalf("status = %q", out)
	}
	if out := runOK(t, "drain", "on"); strings.TrimSpace(out) != "drain=on running=0" {
		t.Fatalf("on = %q", out)
	}
	e, err := openEnv()
	if err != nil {
		t.Fatal(err)
	}
	if !settings.Bool(e.db, settings.KeyDrain, false) {
		t.Fatal("the setting is not on")
	}
	// a running run is counted
	if _, err := e.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, usd, cap_usd, pid)
		VALUES ('r-1', 'p', 'T-1', 'claude', 'm', 's', 'baton/T-1-x', 'main', '/nonexistent', ?, ?, 0, 3, 1)`, dispatch.StateRunning, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	e.close()
	if out := runOK(t, "drain", "status"); strings.TrimSpace(out) != "drain=on running=1" {
		t.Fatalf("status with a run = %q", out)
	}
	if out := runOK(t, "drain", "off"); !strings.HasPrefix(out, "drain=off") {
		t.Fatalf("off = %q", out)
	}
	for _, bad := range [][]string{{"drain"}, {"drain", "maybe"}, {"drain", "on", "off"}} {
		var b bytes.Buffer
		if code := run(bad, &b); code != 2 {
			t.Errorf("baton %v exited %d, want 2", bad, code)
		}
	}
}

func TestBreakerCommandStatusAndReset(t *testing.T) {
	newHome(t)
	runOK(t, "scan")
	if out := runOK(t, "breaker", "status"); !strings.Contains(out, "circuit breaker: ok") {
		t.Fatalf("status = %q", out)
	}
	e, err := openEnv()
	if err != nil {
		t.Fatal(err)
	}
	svc := &breaker.Service{DB: e.db, Cfg: e.cfg.Dispatch.Breaker.Effective()}
	for i := 0; i < 3; i++ {
		svc.RecordFailure("", fmt.Sprintf("anthropic 529 (%d)", i), breaker.KindInfra)
		svc.RecordFailure("proj-x", "gate failed", breaker.KindTask)
	}
	e.close()
	out := runOK(t, "breaker", "status")
	if !strings.Contains(out, "TRIPPED") || !strings.Contains(out, "529") || !strings.Contains(out, "skipped:") {
		t.Fatalf("status = %q", out)
	}
	if out := runOK(t, "breaker", "reset"); !strings.Contains(out, "reset") {
		t.Fatalf("reset = %q", out)
	}
	if out := runOK(t, "breaker", "status"); !strings.Contains(out, "circuit breaker: ok") || strings.Contains(out, "skipped:") {
		t.Fatalf("after reset = %q", out)
	}
}

func TestEgressListAndRules(t *testing.T) {
	newHome(t)
	out := runOK(t, "egress", "list")
	for _, want := range []string{"egress control: off", "registry.npmjs.org", "*.anthropic.com", "proxy.golang.org"} {
		if !strings.Contains(out, want) {
			t.Fatalf("list lacks %q:\n%s", want, out)
		}
	}
	var b bytes.Buffer
	if code := run([]string{"egress"}, &b); code != 2 {
		t.Fatalf("no subcommand: %d", code)
	}
}

func TestEgressRulesFromConfig(t *testing.T) {
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.Server.ForgejoURL = "https://git.example.com"
	has := func(rules []egress.Rule, host string, port int) bool {
		for _, r := range rules {
			if r.Allows(host, port) {
				return true
			}
		}
		return false
	}
	rules, err := egressRules(cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if !has(rules, "pypi.org", 443) || !has(rules, "api.deepseek.com", 443) || has(rules, "git.example.com", 22) || has(rules, "git.example.com", 443) || has(rules, "example.org", 443) {
		t.Fatalf("default rules wrong (Forgejo stays off by default): %v", rules)
	}
	on := true
	cfg.Egress.AllowForgejo = &on
	rules, _ = egressRules(cfg, "")
	if !has(rules, "git.example.com", 22) || !has(rules, "git.example.com", 443) {
		t.Fatalf("allow_forgejo = true adds the Forgejo host: %v", rules)
	}
	// While ssh_url is not set both usual SSH ports are open; once it is, only its port, on its host.
	if !has(rules, "git.example.com", 2222) || has(rules, "git.example.com", 80) {
		t.Fatalf("ports without ssh_url: %v", rules)
	}
	for sshURL, want := range map[string][3]bool{ // 22, 2222, 2022
		"ssh://git@git.example.com:2222/a/b.git": {false, true, false},
		"ssh://git@git.example.com:2022/a/b.git": {false, false, true},
		"ssh://git@git.example.com/a/b.git":      {true, false, false},
		"git@git.example.com:a/b.git":            {true, false, false},
		"ssh://git@ssh.example.com:2222/a/b.git": {false, false, false},
		"ssh://git@git.example.com:x/a/b.git":    {false, false, false},
	} {
		rules, _ = egressRules(cfg, sshURL)
		if got := [3]bool{has(rules, "git.example.com", 22), has(rules, "git.example.com", 2222), has(rules, "git.example.com", 2022)}; got != want || !has(rules, "git.example.com", 443) {
			t.Errorf("%s: ports 22, 2222, 2022 = %v, want %v", sshURL, got, want)
		}
	}
	// [egress] allow replaces the built-in list but not the engines' hosts
	cfg.Egress.Allow = []string{"only.example.net"}
	off := false
	cfg.Egress.AllowForgejo = &off
	rules, _ = egressRules(cfg, "")
	if has(rules, "pypi.org", 443) || !has(rules, "only.example.net", 443) || !has(rules, "api.deepseek.com", 443) || has(rules, "git.example.com", 443) {
		t.Fatalf("custom rules wrong: %v", rules)
	}
	cfg.Egress.Allow = []string{"10.0.0.1"}
	if _, err := egressRules(cfg, ""); err == nil {
		t.Fatal("an address in the allowlist must be refused")
	}
}

func TestEgressCheckAgainstAProxy(t *testing.T) {
	newHome(t)
	front := httptest.NewServer(&egress.Proxy{}) // allows nothing
	defer front.Close()
	var b bytes.Buffer
	code := run([]string{"egress", "check", "--proxy", front.URL, "pypi.org"}, &b)
	if code != 1 || !strings.Contains(b.String(), "FAIL pypi.org") || !strings.Contains(b.String(), "ok   example.org is refused") {
		t.Fatalf("exit %d:\n%s", code, b.String())
	}
	if code := run([]string{"egress", "check", "--proxy", "http://10.0.0.1:1"}, &b); code == 0 {
		t.Fatal("a non-loopback proxy must be refused")
	}
}

// deploy.sh runs `baton drain` with the new binary before it copies the database: it must not migrate it.
func TestDrainCommandDoesNotMigrate(t *testing.T) {
	newHome(t)
	runOK(t, "scan")
	e, err := openEnv()
	if err != nil {
		t.Fatal(err)
	}
	// the schema of an older release: the tables drain touches, none of T-56's
	if _, err := e.db.Exec(`DROP TABLE breaker_projects`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`DELETE FROM goose_db_version WHERE version_id = (SELECT MAX(version_id) FROM goose_db_version)`); err != nil {
		t.Fatal(err)
	}
	e.close()
	runOK(t, "drain", "on")
	runOK(t, "drain", "status")
	e, err = openEnvNoMigrate()
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	var n int
	if err := e.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'breaker_projects'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("baton drain migrated the database (breaker_projects exists: %d, err %v)", n, err)
	}
}
