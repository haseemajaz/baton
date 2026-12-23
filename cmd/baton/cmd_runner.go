package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"os/user"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/dispatch"
	"baton/internal/gomodcache"
	"baton/internal/runner"
)

// The runner's files on the VM. Root's (bootstrap writes them): the config
// and the git config, so the agent user cannot change whom it serves or
// what its own git does. The runner's own (user baton-runner, 0600 in its
// state dir): the Codex login, which it refreshes after Codex runs.
const (
	runnerConfigPath = "/etc/baton-runner/config.toml"
	runnerGitConfig  = "/etc/baton-runner/gitconfig"
	runnerCodexAuth  = "/var/lib/baton-runner/codex-auth.json"
)

func init() {
	register("runner", "server role: run agents for baton serve as the agent user [--config PATH]", cmdRunner)
}

func cmdRunner(args []string, _ io.Writer) int {
	if len(args) > 0 && args[0] == "helper" {
		// The runner starts this as the agent user for each run's files.
		return runner.HelperMain(args[1:], os.Stdin, os.Stdout, os.Stderr)
	}
	fs := flag.NewFlagSet("runner", flag.ContinueOnError)
	path := fs.String("config", runnerConfigPath, "config file (role, server.runner_socket, agent_home, repos_dir, baton_user)")
	check := fs.Bool("check-features", false, "print the runner's features and exit 0, or fail (ExecStartPre of baton-runner.service)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *check {
		// Before anything else: no config, no socket, no cgroup.
		if err := runner.CheckFeatures(os.Stdout); err != nil {
			return fail(err)
		}
		return 0
	}
	cfg, err := config.Load(*path)
	if err != nil {
		return fail(err)
	}
	srv, err := runnerServer(cfg, os.Getuid())
	if err != nil {
		return fail(err)
	}
	if runtime.GOOS == "linux" {
		// The capabilities systemd hands over (CAP_SETUID, CAP_SETGID) must
		// not reach the agents.
		if err := runner.DropInheritableCaps(); err != nil {
			return fail(err)
		}
		// Every run in its own cgroup (baton-runner.service: Delegate=yes);
		// without one the runner refuses to start rather than run agents it
		// cannot kill reliably.
		if srv.Cgroups, err = runner.SystemCgroups(); err != nil {
			return fail(err)
		}
		// Per-run memory.max and pids.max (server.run_memory_mb, run_pids_max).
		srv.Cgroups.MemoryMax = int64(cfg.Server.RunMemoryMB) << 20
		srv.Cgroups.PidsMax = cfg.Server.RunPidsMax
		exe, err := os.Executable()
		if err != nil {
			return fail(err)
		}
		srv.Helper = []string{exe, "runner", "helper"}
	}
	if err := runner.HardenProcessEnv(srv.GitConfig); err != nil {
		return fail(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ln, activated, err := runner.Activated()
	if err != nil {
		return fail(err)
	}
	if !activated {
		// Only outside systemd (a test, a shell): under systemd the socket
		// must be baton-runner.socket's, never one the agent user made.
		if os.Getenv("INVOCATION_ID") != "" {
			return fail(errors.New("baton runner: started by systemd without its socket; start baton-runner.socket (systemctl enable --now baton-runner.socket)"))
		}
		if ln, err = srv.Listen(); err != nil {
			return fail(err)
		}
	}
	warnOldGit()
	srv.Log.Info("baton runner listening", "socket", ln.Addr().String(), "activated", activated, "home", srv.Home, "baton_uid", srv.BatonUID)
	if err := srv.Serve(ctx, ln); err != nil {
		return fail(err)
	}
	return 0
}

// runnerServer builds the runner for cfg; self is the uid it runs as. It
// refuses anything but the server role, and running as root, as Baton's
// user or as the agent user: the runner is a third user (baton-runner) that
// owns its cgroups and starts every process of a run as the agent user.
func runnerServer(cfg config.Config, self int) (*runner.Server, error) {
	if cfg.Role != config.RoleServer {
		return nil, fmt.Errorf("baton runner runs in the server role only (role is %q)", cfg.Role)
	}
	if self == 0 {
		return nil, errors.New("baton runner must not run as root; it runs as user baton-runner (baton-runner.service)")
	}
	// Baton's primary group is group baton (bootstrap.sh: useradd --user-group).
	batonUID, batonGID, err := lookupIDs("server.baton_user", cfg.Server.BatonUser)
	if err != nil {
		return nil, err
	}
	if batonUID == self {
		return nil, errors.New("baton runner must run as its own user (baton-runner), not as " + cfg.Server.BatonUser)
	}
	agentUID, agentGID, err := lookupIDs("server.agent_user", cfg.Server.AgentUser)
	if err != nil {
		return nil, err
	}
	if agentUID == self {
		return nil, errors.New("baton runner must run as its own user (baton-runner), not as the agent user " + cfg.Server.AgentUser)
	}
	if agentUID == 0 || agentUID == batonUID {
		return nil, fmt.Errorf("server.agent_user %q must be a user of its own", cfg.Server.AgentUser)
	}
	if cfg.Server.AgentHome == "" || cfg.Server.ReposDir == "" || cfg.Server.RunnerSocket == "" {
		return nil, errors.New("server.agent_home, server.repos_dir and server.runner_socket must be set")
	}
	return &runner.Server{Socket: cfg.Server.RunnerSocket, BatonUID: batonUID, BatonGID: uint32(batonGID), Home: cfg.Server.AgentHome, ReposDir: cfg.Server.ReposDir,
		GitConfig: runnerGitConfig, CodexAuth: runnerCodexAuth, Log: slog.New(slog.NewTextHandler(os.Stderr, nil)),
		Agent:      &runner.AgentUser{Name: cfg.Server.AgentUser, UID: uint32(agentUID), GID: uint32(agentGID)},
		EngineBins: cfg.Engines.Bins, Agy: agyRunner(cfg),
		Retain: time.Duration(cfg.Retention.AgentFileDays) * 24 * time.Hour}, nil
}

// lookupIDs returns the uid and primary gid of the user named by a setting.
func lookupIDs(setting, name string) (int, int, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, 0, fmt.Errorf("%s %q: %w", setting, name, err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("%s %q: uid %q", setting, name, u.Uid)
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("%s %q: gid %q", setting, name, u.Gid)
	}
	return int(uid), int(gid), nil
}

// wireRemote makes d run every agent through the runner (server role):
// agents run only as baton-agent, never inside Baton's process.
func wireRemote(cfg config.Config, d *dispatch.Dispatcher, creds credentials.Store) {
	if cfg.Role != config.RoleServer {
		return
	}
	d.Remote = &runner.Client{Socket: cfg.Server.RunnerSocket}
	if dir := gomodcache.Dir(cfg.Server.ReposDir); dir != "" {
		d.GoModules = &gomodcache.Cache{Dir: dir, Group: cfg.Server.ReposDir}
	}
	warnOldGit()
	if creds != nil {
		d.Token = func() (string, error) { return creds.Get("claude-token") }
	}
}

// warnOldGit says when git is older than 2.46: its fetch does not check the
// objects of a bundle, so every bundle import checks them itself (slower).
func warnOldGit() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if !dispatch.GitChecksBundles(ctx) {
		slog.Warn("git is older than 2.46 (or its version is unknown): bundle imports check every object with git unpack-objects --strict")
	}
}
