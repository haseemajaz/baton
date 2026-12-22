package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"baton/internal/config"
	"baton/internal/mcpserver"
	"baton/internal/projects"
	"baton/internal/satellite"
	"baton/internal/state"
)

func init() {
	register("mcp", "MCP server on stdin/stdout for Claude Code and Codex (log: <data dir>/mcp.log)", cmdMCP)
}

// cmdMCP serves MCP on stdio. stdout is the protocol: nothing else may be
// written there, so logs go to <DataDir>/mcp.log and fatal errors to stderr.
// mcpOptions builds the MCP server's options. In the satellite role the
// backlog tools of server-homed projects go to the server (Remote), so the
// Mac never writes their BACKLOG.md.
func mcpOptions(e *env, wd string, log *slog.Logger) (mcpserver.Options, error) {
	o := mcpserver.Options{
		DB: e.db, Config: e.cfg, Cwd: wd, Version: version, Logger: log,
		OnMissing: func(db *state.DB, p projects.Project, tool string) {
			if onMissing != nil {
				onMissing(db, p, tool)
			}
		},
	}
	if e.cfg.Role == config.RoleSatellite {
		creds, err := credentialStore(e.cfg)
		if err != nil {
			return o, err
		}
		o.Remote = &satellite.Client{DB: e.db, Cfg: e.cfg, Creds: creds, Logger: log}
	}
	return o, nil
}

func cmdMCP(args []string, _ io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintln(os.Stderr, "usage: baton mcp (no arguments; the working directory picks the default project)")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	if err := os.MkdirAll(e.cfg.DataDir, 0o700); err != nil {
		return fail(err)
	}
	logf, err := os.OpenFile(filepath.Join(e.cfg.DataDir, "mcp.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = logf.Close() }()
	log := slog.New(slog.NewJSONHandler(logf, &slog.HandlerOptions{Level: slog.LevelInfo})).With("pid", os.Getpid())
	wd, err := os.Getwd()
	if err != nil {
		return fail(err)
	}
	log.Info("baton mcp start", "version", version, "cwd", wd)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	opts, err := mcpOptions(e, wd, log)
	if err != nil {
		return fail(err)
	}
	err = mcpserver.RunStdio(ctx, opts)
	if err != nil {
		log.Error("baton mcp stopped", "error", err.Error())
		return fail(err)
	}
	log.Info("baton mcp stopped")
	return 0
}
