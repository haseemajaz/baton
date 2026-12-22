package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"baton/internal/agents"
	"baton/internal/config"
	"baton/internal/state"
)

func init() {
	register("doctor", "check the installation and tools", cmdDoctor)
}

type probe struct {
	name string
	run  func() (ok bool, detail string)
}

func cmdDoctor(_ []string, out io.Writer) int {
	home := config.Home()
	cfg, cfgErr := config.Load(config.DefaultPath())
	repo := cfg.BatonRepo
	probes := []probe{
		{"binary on PATH", func() (bool, string) {
			p, err := exec.LookPath("baton")
			return err == nil, p
		}},
		{"config", func() (bool, string) {
			if cfgErr != nil {
				return false, cfgErr.Error()
			}
			return true, config.DefaultPath()
		}},
		{"role", func() (bool, string) { return true, serveMode(cfg) }},
		{"state database", func() (bool, string) {
			db, err := state.Open(cfg.StatePath())
			if err != nil {
				return false, err.Error()
			}
			_ = db.Close()
			return true, cfg.StatePath()
		}},
		{"upgrade: names and roots", upgradeProbe},
		{"git identity rules", func() (bool, string) {
			n, m := len(cfg.Audit.Identity), len(cfg.Git.NameRules)
			if n == 0 && m == 0 {
				return true, "none configured ([[audit.identity]], [[git.name_rule]]): repo identities are not checked, commits use the repo's or [git] name"
			}
			return true, fmt.Sprintf("%d audit rule(s), %d name rule(s)", n, m)
		}},
		{"brain vault", func() (bool, string) {
			_, err := os.Stat(filepath.Join(cfg.VaultPath, "02_Projects"))
			return err == nil, cfg.VaultPath
		}},
		{"subagent model (Claude)", func() (bool, string) {
			m, byBaton, err := agents.SubagentModel(filepath.Join(home, ".claude", "settings.json"))
			switch {
			case err != nil:
				return false, err.Error()
			case m == "":
				return false, "not set: general-purpose subagents run on the main model (run: baton hooks install)"
			case byBaton:
				return true, m + " (set by baton)"
			}
			return true, m + " (set by you)"
		}},
		{"skills linked (Claude)", linkedAll(filepath.Join(repo, "kit/skills"), filepath.Join(home, ".claude/skills"))},
		{"skills linked (Codex)", linkedAll(filepath.Join(repo, "kit/skills"), filepath.Join(home, ".codex/skills"))},
		{"agents linked (Claude)", linkedAll(filepath.Join(repo, "kit/claude/agents"), filepath.Join(home, ".claude/agents"))},
		{"agents linked (Codex)", linkedAll(filepath.Join(repo, "kit/codex/agents"), filepath.Join(home, ".codex/agents"))},
		{"workflow block (Claude)", hasLine(filepath.Join(home, ".claude/CLAUDE.md"), "<!-- baton:start -->")},
		{"workflow block (Codex)", hasLine(filepath.Join(home, ".codex/AGENTS.md"), "<!-- baton:start -->")},
		{"MCP registered (Codex)", hasLine(filepath.Join(home, ".codex/config.toml"), "[mcp_servers.baton]")},
		{"MCP registered (Claude)", func() (bool, string) {
			if _, err := exec.LookPath("claude"); err != nil {
				return false, "claude CLI not found"
			}
			err := exec.Command("claude", "mcp", "get", "baton").Run()
			return err == nil, "claude mcp get baton"
		}},
		{"hooks (Claude)", func() (bool, string) {
			st, err := agents.ClaudeHooksStatus(claudeSettingsPath())
			if err != nil {
				return false, err.Error()
			}
			if len(st.Missing) > 0 {
				return false, "missing: " + strings.Join(st.Missing, ", ") + " (run: baton hooks install)"
			}
			return true, fmt.Sprintf("%d events", len(st.Installed))
		}},
	}
	if runtime.GOOS == "darwin" { // launchd runs the installer's jobs; Linux has nothing to check here
		probes = append(probes, probe{"launchd serve", launchd("com.baton.serve")}, probe{"launchd weekly", launchd("com.baton.weekly")})
	}
	for _, t := range doctorTools {
		probes = append(probes, probe{"tool " + t, func() (bool, string) {
			p, err := exec.LookPath(t)
			if err != nil {
				return false, "not installed (that check is skipped)"
			}
			return true, p
		}})
	}
	bad := 0
	for _, p := range probes {
		ok, detail := p.run()
		mark := "ok  "
		if !ok {
			mark = "warn"
			bad++
		}
		fmt.Fprintf(out, "%s %-26s %s\n", mark, p.name, detail)
	}
	fmt.Fprintf(out, "%d warnings\n", bad)
	return 0
}

// upgradeProbe is the doctor line for the settings an upgraded installation may still be missing.
func upgradeProbe() (bool, string) {
	e, err := openEnvNoMigrate()
	if err != nil {
		return true, "skipped: " + err.Error()
	}
	defer e.close()
	fs, err := upgradeFindings(e)
	if err != nil {
		fs = append(fs, upgradeFinding{Message: "a check could not run: " + err.Error()})
	}
	if len(fs) == 0 {
		return true, "work_profile_name, [[roots]] and the other upgrade settings cover the stored data"
	}
	msgs := make([]string, len(fs))
	for i, f := range fs {
		msgs[i] = f.Message
	}
	return false, strings.Join(msgs, " | ")
}

// doctorTools are the external binaries gate checks need on PATH. govulncheck
// is absent: the gate runs it with `go run` at a pinned version.
var doctorTools = []string{"git", "gitleaks", "golangci-lint", "ruff", "shellcheck", "npx", "pwsh", "pip-audit"}

func linkedAll(srcDir, dstDir string) func() (bool, string) {
	return func() (bool, string) {
		entries, err := os.ReadDir(srcDir)
		if err != nil {
			return false, err.Error()
		}
		var missing []string
		n := 0
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") { // .DS_Store and other Finder files are never linked
				continue
			}
			n++
			dst := filepath.Join(dstDir, e.Name())
			if t, err := os.Readlink(dst); err != nil || t != filepath.Join(srcDir, e.Name()) {
				missing = append(missing, e.Name())
			}
		}
		if len(missing) > 0 {
			return false, "missing: " + strings.Join(missing, ", ")
		}
		return true, fmt.Sprintf("%d linked", n)
	}
}

func hasLine(path, needle string) func() (bool, string) {
	return func() (bool, string) {
		b, err := os.ReadFile(path)
		if err != nil {
			return false, err.Error()
		}
		return strings.Contains(string(b), needle), path
	}
}

func launchd(label string) func() (bool, string) {
	return func() (bool, string) {
		err := exec.Command("launchctl", "print", fmt.Sprintf("gui/%d/%s", os.Getuid(), label)).Run()
		return err == nil, label
	}
}

// serveMode describes what `baton serve` runs in this configuration.
func serveMode(cfg config.Config) string {
	switch {
	case cfg.Headless():
		return "satellite, headless: no local UI (use " + cfg.Satellite.ServerURL + "); dispatcher on for Mac-homed projects"
	case cfg.Role == config.RoleSatellite:
		return fmt.Sprintf("satellite: UI on 127.0.0.1:%d, dispatcher on, syncing with %s", cfg.Port, cfg.Satellite.ServerURL)
	case cfg.Role == config.RoleServer:
		return fmt.Sprintf("server: UI on 127.0.0.1:%d behind %s", cfg.Port, cfg.Server.PublicHost)
	}
	return fmt.Sprintf("local: UI on 127.0.0.1:%d", cfg.Port)
}
