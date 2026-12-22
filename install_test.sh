#!/usr/bin/env bash
# Runs install.sh against a temp HOME: idempotent install, then uninstall restores the original files.
set -euo pipefail
REPO="$(cd "$(dirname "$0")" && pwd)"
T="$(mktemp -d)"; trap 'chmod -R u+w "$T" 2>/dev/null; rm -rf "$T"' EXIT
GOMODCACHE="$(go env GOMODCACHE)"; GOCACHE="$(go env GOCACHE)"; GOPATH="$(go env GOPATH)"; export GOMODCACHE GOCACHE GOPATH
export HOME="$T/home" BATON_SKIP_UI=1 BATON_SKIP_LAUNCHD=1 BATON_BIN_DIR="$T/home/.local/bin"
mkdir -p "$HOME/.claude" "$HOME/.codex/skills" "$HOME/.codex/agents" "$T/stub"
# CLAUDE.md is a symlink into a dotfiles dir with a non-default mode: both must survive.
mkdir -p "$T/dotfiles"
printf '# Mine\n\nkeep me\n' >"$T/dotfiles/CLAUDE.md"
chmod 640 "$T/dotfiles/CLAUDE.md"
ln -s "$T/dotfiles/CLAUDE.md" "$HOME/.claude/CLAUDE.md"
printf '<!-- othertool:start -->\nother\n<!-- othertool:end -->\n' >"$HOME/.codex/AGENTS.md"
printf 'model = "x"\n\n[projects."/a"]\ntrust_level = "trusted"\n' >"$HOME/.codex/config.toml"
# Claude Code settings with an existing hook: baton adds its hooks next to it, uninstall restores the bytes.
cat >"$HOME/.claude/settings.json" <<'J'
{
  "model": "opus",
  "hooks": {
    "Stop": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "/x/.claude/hooks/cc-status-async.sh"
          }
        ]
      }
    ]
  }
}
J
cp "$HOME/.claude/settings.json" "$T/settings.orig"
cp "$HOME/.claude/CLAUDE.md" "$T/claude.orig"; cp "$HOME/.codex/AGENTS.md" "$T/agents.orig"; cp "$HOME/.codex/config.toml" "$T/config.orig"
cat >"$T/stub/claude" <<'S'
#!/bin/sh
case "$1 $2" in "mcp get") [ -f "$HOME/.claudemcp" ] ;; "mcp add") touch "$HOME/.claudemcp" ;; "mcp remove") rm -f "$HOME/.claudemcp" ;; esac
S
chmod +x "$T/stub/claude"; export PATH="$T/stub:$PATH"

fail() { echo "FAIL: $*" >&2; exit 1; }
mode() { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }
symlink_ok() { [ -L "$HOME/.claude/CLAUDE.md" ] && [ "$(readlink "$HOME/.claude/CLAUDE.md")" = "$T/dotfiles/CLAUDE.md" ] && [ "$(mode "$T/dotfiles/CLAUDE.md")" = 640 ]; }
"$REPO/install.sh" >/dev/null
"$REPO/install.sh" >/dev/null   # second run must be a no-op for blocks/config
symlink_ok || fail "CLAUDE.md symlink or mode not kept by install"
grep -q 'baton:start' "$T/dotfiles/CLAUDE.md" || fail "block not written through the symlink"
[ "$(grep -c 'baton:start' "$HOME/.claude/CLAUDE.md")" = 1 ] || fail "claude block count"
[ "$(grep -c 'baton:start' "$HOME/.codex/AGENTS.md")" = 1 ] || fail "codex block count"
grep -q 'othertool:start' "$HOME/.codex/AGENTS.md" || fail "another tool's block lost"
[ "$(grep -c 'mcp_servers.baton' "$HOME/.codex/config.toml")" = 1 ] || fail "codex mcp count"
[ -L "$HOME/.claude/skills/backlog" ] && [ -L "$HOME/.codex/skills/standards-core" ] || fail "skill links"
[ -L "$HOME/.claude/agents/explorer.md" ] && [ -L "$HOME/.codex/agents/baton-reviewer.toml" ] || fail "agent links"
[ -f "$HOME/.claudemcp" ] || fail "claude mcp not registered"
"$HOME/.local/bin/baton" version >/dev/null || fail "binary"
for e in SessionStart UserPromptSubmit PreToolUse PermissionRequest Notification PostToolUse Stop SessionEnd; do
  [ "$(grep -c "\"command\": \"$HOME/.local/bin/baton hook $e\"" "$HOME/.claude/settings.json")" = 1 ] || fail "claude hook $e count"
done
grep -q 'cc-status-async.sh' "$HOME/.claude/settings.json" || fail "existing claude hook lost"
grep -q '^8/8 ' < <("$HOME/.local/bin/baton" hooks status) || fail "hooks status"
# A user-added subtable of the baton MCP server must be removed on uninstall too.
printf '\n[mcp_servers.baton.env]\nBATON_X = "1"\n' >>"$HOME/.codex/config.toml"
# Unbalanced markers on uninstall: abort before changing anything.
cp "$HOME/.codex/AGENTS.md" "$T/agents.installed"; cp "$T/dotfiles/CLAUDE.md" "$T/claude.installed"
grep -vxF '<!-- baton:end -->' "$T/agents.installed" >"$HOME/.codex/AGENTS.md"
cp "$HOME/.codex/AGENTS.md" "$T/agents.broken"
if "$REPO/install.sh" --uninstall >/dev/null 2>"$T/err"; then fail "uninstall accepted unbalanced markers"; fi
grep -q 'unbalanced' "$T/err" || fail "no unbalanced-marker error on uninstall: $(cat "$T/err")"
cmp -s "$HOME/.codex/AGENTS.md" "$T/agents.broken" || fail "AGENTS.md changed by uninstall despite unbalanced markers"
cmp -s "$T/dotfiles/CLAUDE.md" "$T/claude.installed" || fail "CLAUDE.md changed by aborted uninstall"
cp "$T/agents.installed" "$HOME/.codex/AGENTS.md"
"$REPO/install.sh" --uninstall >/dev/null
symlink_ok || fail "CLAUDE.md symlink or mode not kept by uninstall"
cmp -s "$HOME/.claude/CLAUDE.md" "$T/claude.orig" || { diff "$T/claude.orig" "$HOME/.claude/CLAUDE.md"; fail "CLAUDE.md not restored"; }
cmp -s "$HOME/.codex/AGENTS.md" "$T/agents.orig" || { diff "$T/agents.orig" "$HOME/.codex/AGENTS.md"; fail "AGENTS.md not restored"; }
cmp -s "$HOME/.claude/settings.json" "$T/settings.orig" || { diff "$T/settings.orig" "$HOME/.claude/settings.json"; fail "settings.json not restored"; }
cmp -s "$HOME/.codex/config.toml" "$T/config.orig" || { diff "$T/config.orig" "$HOME/.codex/config.toml"; fail "config.toml not restored"; }
[ ! -e "$HOME/.claude/skills/backlog" ] || fail "link left behind"
[ ! -f "$HOME/.claudemcp" ] || fail "claude mcp left"

# launchd (T-100): the old job is still shutting down for a while after bootout; the reload waits and starts it.
cat >"$T/stub/launchctl" <<'S'
#!/bin/sh
f="$LAUNCHD_STATE/$(basename "$(printf '%s' "${3:-$2}")" .plist)"
echo "$1" >>"$LAUNCHD_STATE/calls"
case "$1" in
  bootout) echo 3 >"$f.left" ;;
  print) n=$(cat "$f.left" 2>/dev/null || echo 0); [ "$n" -gt 0 ] || exit 1; echo $((n - 1)) >"$f.left" ;;
  bootstrap) [ "$(cat "$f.left" 2>/dev/null || echo 0)" = "${LAUNCHD_STUCK:-0}" ] || { echo "Bootstrap failed: 5: Input/output error" >&2; exit 5; }; : >"$f.up" ;;
esac
S
chmod +x "$T/stub/launchctl"; mkdir "$T/launchd"
export LAUNCHD_STATE="$T/launchd" BATON_LAUNCHD_PAUSE=0
[ "$(command -v launchctl)" = "$T/stub/launchctl" ] || fail "the launchctl stub is not used"
BATON_SKIP_LAUNCHD='' "$REPO/install.sh" >/dev/null || fail "install with a job that ends slowly"
[ -f "$T/launchd/com.baton.serve.up" ] && [ -f "$T/launchd/com.baton.weekly.up" ] || fail "a launchd job was not started: $(cat "$T/launchd/calls")"
rm -f "$T/launchd"/*.up
if BATON_SKIP_LAUNCHD='' LAUNCHD_STUCK=9 "$REPO/install.sh" >/dev/null 2>"$T/err"; then fail "install hid a job that does not start"; fi
grep -q 'it is stopped now' "$T/err" || fail "no word that the job is stopped: $(cat "$T/err")"
"$REPO/install.sh" --uninstall >/dev/null

# Unbalanced markers on install: abort before changing anything.
printf '# Mine\n<!-- baton:start -->\nhalf a block\n\nmore of mine\n' >"$HOME/.codex/AGENTS.md"
cp "$HOME/.codex/AGENTS.md" "$T/unbalanced.orig"
if "$REPO/install.sh" >/dev/null 2>"$T/err"; then fail "install accepted unbalanced markers"; fi
grep -q 'unbalanced' "$T/err" || fail "no unbalanced-marker error: $(cat "$T/err")"
cmp -s "$HOME/.codex/AGENTS.md" "$T/unbalanced.orig" || fail "AGENTS.md changed despite unbalanced markers"
cmp -s "$HOME/.claude/CLAUDE.md" "$T/claude.orig" || fail "CLAUDE.md changed by aborted install"
echo "install_test: ok"
