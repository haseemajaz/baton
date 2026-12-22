package main

import (
	"errors"
	"io"
	"os"
	"os/user"
	"strings"
	"syscall"
	"testing"

	"baton/internal/config"
	"baton/internal/runner"
)

func TestRunnerServerConfig(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	base := config.Default()
	base.Role = config.RoleServer
	base.Server.BatonUser = "root"   // Baton is someone else than this test
	base.Server.AgentUser = "nobody" // and so are the agents
	for _, tc := range []struct {
		name string
		mod  func(c *config.Config)
		want string
	}{
		{"server role", func(*config.Config) {}, ""},
		{"local role refused", func(c *config.Config) { c.Role = config.RoleLocal }, "server role only"},
		{"satellite role refused", func(c *config.Config) { c.Role = config.RoleSatellite }, "server role only"},
		{"running as Baton's user refused", func(c *config.Config) { c.Server.BatonUser = me.Username }, "its own user"},
		{"running as the agent user refused", func(c *config.Config) { c.Server.AgentUser = me.Username }, "not as the agent user"},
		{"unknown agent user", func(c *config.Config) { c.Server.AgentUser = "no-such-user-baton-test" }, "agent_user"},
		{"agents as Baton's user refused", func(c *config.Config) { c.Server.AgentUser = "root" }, "user of its own"},
		{"unknown Baton user", func(c *config.Config) { c.Server.BatonUser = "no-such-user-baton-test" }, "baton_user"},
		{"no agent home", func(c *config.Config) { c.Server.AgentHome = "" }, "agent_home"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mod(&cfg)
			srv, err := runnerServer(cfg, os.Getuid())
			if tc.want == "" {
				if err != nil || srv.BatonUID != 0 || srv.BatonGID != 0 || srv.Socket != "/run/baton-runner.sock" || srv.Home != "/srv/agent" || srv.ReposDir != "/srv/baton/repos" ||
					srv.GitConfig != "/etc/baton-runner/gitconfig" || srv.CodexAuth != "/var/lib/baton-runner/codex-auth.json" ||
					srv.Agent == nil || srv.Agent.Name != "nobody" || srv.Agent.UID == 0 {
					t.Fatalf("server %+v, %v", srv, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// The runner refuses to run as root.
func TestRunnerServerRefusesRoot(t *testing.T) {
	cfg := config.Default()
	cfg.Role = config.RoleServer
	if _, err := runnerServer(cfg, 0); err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("err = %v", err)
	}
}

// --check-features needs no config, socket or cgroup: it is the unit's
// ExecStartPre and deploy.sh runs it as root.
func TestRunnerCheckFeatures(t *testing.T) {
	if errors.Is(runner.CheckFeatures(io.Discard), syscall.ENOTSUP) {
		t.Skip("a cgo build (go test -race) cannot change every thread's capabilities; CI also runs this test with CGO_ENABLED=0, as releases are built")
	}
	if rc := cmdRunner([]string{"--check-features", "--config", "/nonexistent/baton-runner.toml"}, nil); rc != 0 {
		t.Fatalf("exit %d", rc)
	}
	if rc := cmdRunner([]string{"--no-such-flag"}, nil); rc != 2 {
		t.Fatalf("unknown flag: exit %d", rc)
	}
}
