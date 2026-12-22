package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"baton/internal/agents"
	"baton/internal/config"
)

func init() {
	register("hook", "record a Claude Code hook event from stdin (called by the hooks): baton hook <Event>", cmdHook)
	register("hooks", "manage baton's Claude Code hooks: baton hooks install [--bin path] | uninstall | status", cmdHooks)
}

// cmdHook appends the hook payload to the spool. It never opens SQLite,
// never writes to stdout (SessionStart/UserPromptSubmit stdout would become
// model context) and always exits 0; errors go to <DataDir>/hook.log.
func cmdHook(args []string, _ io.Writer) (code int) {
	var dataDir string
	defer func() {
		if r := recover(); r != nil {
			hookLog(dataDir, fmt.Sprintf("panic: %v", r))
		}
		code = 0
	}()
	event := ""
	if len(args) > 0 {
		event = args[0]
	}
	payload, readErr := io.ReadAll(os.Stdin)
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		cfg = config.Default()
		hookLog(cfg.DataDir, "config: "+err.Error())
	}
	dataDir = cfg.DataDir
	if readErr != nil {
		hookLog(dataDir, "read stdin: "+readErr.Error())
		return 0
	}
	if err := agents.AppendHook(dataDir, event, payload); err != nil {
		hookLog(dataDir, event+": "+err.Error())
	}
	return 0
}

// hookLog appends one line to <dataDir>/hook.log, ignoring failures.
func hookLog(dataDir, msg string) {
	if dataDir == "" {
		return
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(dataDir, "hook.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(f, "%s %s\n", time.Now().Format(time.RFC3339), strings.ReplaceAll(msg, "\n", " "))
	_ = f.Close()
}

func claudeSettingsPath() string { return filepath.Join(config.Home(), ".claude", "settings.json") }

func cmdHooks(args []string, out io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: baton hooks install [--bin path] | uninstall | status")
		return 2
	}
	fs := flag.NewFlagSet("hooks "+args[0], flag.ContinueOnError)
	bin := fs.String("bin", "", "baton binary the hooks run (default: this executable)")
	settings := fs.String("settings", claudeSettingsPath(), "Claude Code settings file")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		return fail(err)
	}
	backups := filepath.Join(cfg.DataDir, "backups")
	switch args[0] {
	case "install":
		b := *bin
		if b == "" {
			exe, err := os.Executable()
			if err != nil {
				return fail(err)
			}
			if r, err := filepath.EvalSymlinks(exe); err == nil {
				exe = r
			}
			b = exe
		}
		changed, err := agents.InstallClaudeHooks(*settings, b, backups)
		if err != nil {
			return fail(err)
		}
		if changed {
			fmt.Fprintf(out, "installed baton hooks in %s (backup in %s)\n", *settings, backups)
		} else {
			fmt.Fprintf(out, "baton hooks already installed in %s\n", *settings)
		}
		// the status line records Claude's plan limits, then runs the previous one
		if changed, err := agents.InstallClaudeStatusLine(*settings, b, backups, cfg.DataDir); err != nil {
			return fail(err)
		} else if changed {
			fmt.Fprintf(out, "set statusLine to baton statusline in %s (previous kept in %s)\n", *settings, agents.StatusLinePrevPath(cfg.DataDir))
		}
		// route subagents without a model of their own to the cheaper model
		if changed, err := agents.InstallSubagentModel(*settings, cfg.Models.Subagent, backups); err != nil {
			return fail(err)
		} else if changed {
			fmt.Fprintf(out, "set %s=%s in %s\n", agents.SubagentModelEnv, cfg.Models.Subagent, *settings)
		}
	case "uninstall":
		changed, err := agents.UninstallClaudeHooks(*settings, backups)
		if err != nil {
			return fail(err)
		}
		if changed {
			fmt.Fprintf(out, "removed baton hooks from %s\n", *settings)
		} else {
			fmt.Fprintf(out, "no baton hooks in %s\n", *settings)
		}
		if changed, err := agents.UninstallClaudeStatusLine(*settings, backups, cfg.DataDir); err != nil {
			return fail(err)
		} else if changed {
			fmt.Fprintf(out, "restored the previous statusLine in %s\n", *settings)
		}
		if changed, err := agents.UninstallSubagentModel(*settings, backups); err != nil {
			return fail(err)
		} else if changed {
			fmt.Fprintf(out, "removed %s from %s\n", agents.SubagentModelEnv, *settings)
		}
	case "status":
		st, err := agents.ClaudeHooksStatus(*settings)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(out, "%d/%d baton hooks in %s\n", len(st.Installed), len(agents.HookEvents), *settings)
		if len(st.Missing) > 0 {
			fmt.Fprintf(out, "missing: %s\n", strings.Join(st.Missing, ", "))
		}
		if ok, err := agents.ClaudeStatusLineInstalled(*settings); err != nil {
			return fail(err)
		} else if ok {
			fmt.Fprintln(out, "statusLine: baton statusline")
		} else {
			fmt.Fprintln(out, "statusLine: not baton's (plan limits of Claude are not recorded)")
		}
	default:
		fmt.Fprintf(os.Stderr, "baton hooks: unknown subcommand %q\n", args[0])
		return 2
	}
	return 0
}
