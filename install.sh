#!/usr/bin/env bash
# Install or remove baton: binary, kit links, workflow blocks, MCP registration, Claude Code hooks, launchd jobs.
# Usage: ./install.sh [--dry-run] | ./install.sh --uninstall
set -euo pipefail

REPO="$(cd "$(dirname "$0")" && pwd)"
BIN_DIR="${BATON_BIN_DIR:-$HOME/.local/bin}"
BIN="$BIN_DIR/baton"
DATA="$HOME/.local/share/baton"
MANIFEST="$DATA/install-manifest.txt"
BACKUPS="$DATA/backups"
AGENTS_DIR="$HOME/Library/LaunchAgents"
START='<!-- baton:start -->'
END='<!-- baton:end -->'
DRY=0
MODE=install

for a in "$@"; do
  case "$a" in
    --dry-run) DRY=1 ;;
    --uninstall) MODE=uninstall ;;
    *) echo "usage: $0 [--dry-run] [--uninstall]" >&2; exit 2 ;;
  esac
done

say() { printf '%s\n' "$*"; }
do_() { if [ "$DRY" = 1 ]; then say "would: $*"; else "$@"; fi; }
record() { [ "$DRY" = 1 ] || printf '%s\n' "$*" >>"$MANIFEST"; }
in_manifest() { [ -f "$MANIFEST" ] && grep -qxF "$*" "$MANIFEST"; }

backup() { # backup <file> -> prints backup path
  local f="$1" b
  b="$BACKUPS/$(date +%Y%m%d-%H%M%S)-$(basename "$f")"
  [ "$DRY" = 1 ] || cp -p "$f" "$b"
  printf '%s' "$b"
}

link() { # link <src> <dst>
  local src="$1" dst="$2"
  if [ -L "$dst" ]; then
    [ "$(readlink "$dst")" = "$src" ] && return 0
    do_ rm "$dst"
  elif [ -e "$dst" ]; then
    say "skip: $dst exists and is not a baton link"
    return 0
  fi
  do_ mkdir -p "$(dirname "$dst")"
  do_ ln -s "$src" "$dst"
  in_manifest "link $dst" || record "link $dst"
  [ "$DRY" = 1 ] || say "linked $dst"
}

check_markers() { # check_markers <file>: abort unless baton markers are balanced (no nesting)
  [ -f "$1" ] || return 0
  awk -v s="$START" -v e="$END" '$0==s{if(open)bad=1; open=1} $0==e{if(!open)bad=1; open=0} END{exit (bad||open)?1:0}' "$1" || {
    echo "error: unbalanced baton markers in $1 ($START / $END); fix the file by hand, nothing was changed" >&2
    exit 1
  }
}

strip_block() { # strip_block <file>: print file without the baton block (markers must be balanced)
  awk -v s="$START" -v e="$END" '$0==s{skip=1;next} $0==e{skip=0;next} !skip' "$1"
}

trim_trailing_blank() { awk 'NF{last=NR} {line[NR]=$0} END{for(i=1;i<=last;i++) print line[i]}'; }

write_through() { # write_through <tmp> <file>: replace contents in place, keeping symlinks and mode
  cat "$1" >"$2"
  rm -f "$1"
}

put_block() { # put_block <file>
  local f="$1" tmp
  do_ mkdir -p "$(dirname "$f")"
  [ -f "$f" ] || { do_ touch "$f"; in_manifest "created $f" || record "created $f"; }
  if [ "$DRY" = 1 ]; then say "would: write baton block into $f"; return 0; fi
  if ! in_manifest "block $f" && [ -s "$f" ]; then record "block $f $(backup "$f")"; elif ! in_manifest "block $f"; then record "block $f -"; fi
  check_markers "$f"
  tmp="$(mktemp)"
  { strip_block "$f" | trim_trailing_blank
    printf '\n%s\n' "$START"; cat "$REPO/kit/workflow.md"; printf '%s\n' "$END"; } >"$tmp"
  write_through "$tmp" "$f"
  say "workflow block in $f"
}

codex_mcp() {
  local f="$HOME/.codex/config.toml"
  [ -f "$f" ] || { say "skip: $f missing (Codex not configured)"; return 0; }
  grep -q '^\[mcp_servers\.baton\]' "$f" && return 0
  if [ "$DRY" = 1 ]; then say "would: add [mcp_servers.baton] to $f"; return 0; fi
  record "codexmcp $f $(backup "$f")"
  printf '\n[mcp_servers.baton]\ncommand = "%s"\nargs = ["mcp"]\n' "$BIN" >>"$f"
  say "registered baton MCP in $f"
}

claude_mcp() {
  command -v claude >/dev/null 2>&1 || { say "skip: claude CLI not found"; return 0; }
  claude mcp get baton >/dev/null 2>&1 && return 0
  do_ claude mcp add --scope user baton -- "$BIN" mcp >/dev/null
  record "claudemcp"
  [ "$DRY" = 1 ] || say "registered baton MCP in Claude Code"
}

claude_hooks() { # live session state: Claude Code hooks call `baton hook <Event>`
  [ -d "$HOME/.claude" ] || { say "skip: $HOME/.claude missing (Claude Code not configured)"; return 0; }
  if [ "$DRY" = 1 ]; then say "would: $BIN hooks install --bin $BIN"; return 0; fi
  "$BIN" hooks install --bin "$BIN" </dev/null
  in_manifest "claudehooks" || record "claudehooks"
}

# bootout returns before the old process has ended (baton serve finishes its requests first), and bootstrap
# fails until it has: wait for the job to be gone, then try a few times.
reload_job() { # reload_job <domain> <name> <plist>
  local pause="${BATON_LAUNCHD_PAUSE:-1}"
  launchctl bootout "$1/$2" >/dev/null 2>&1 || true
  for _ in $(seq 1 30); do
    launchctl print "$1/$2" >/dev/null 2>&1 || break
    sleep "$pause"
  done
  for _ in 1 2 3 4 5; do
    if launchctl bootstrap "$1" "$3" 2>/dev/null; then return 0; fi
    sleep "$pause"
  done
  launchctl bootstrap "$1" "$3"
}

plist() { # plist <name>
  local name="$1" dst="$AGENTS_DIR/$1.plist"
  if [ "$DRY" = 1 ]; then say "would: install $dst"; return 0; fi
  mkdir -p "$AGENTS_DIR"
  sed -e "s#@BIN@#$BIN#g" -e "s#@DATA@#$DATA#g" -e "s#@HOME@#$HOME#g" -e "s#@PATH@#$BIN_DIR:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin#g" \
    "$REPO/launchd/$name.plist.tmpl" >"$dst"
  reload_job "gui/$(id -u)" "$name" "$dst" || {
    say "launchd job $name could not be started; it is stopped now. Try: launchctl bootstrap gui/$(id -u) $dst" >&2
    return 1
  }
  in_manifest "plist $dst" || record "plist $dst"
  say "launchd job $name loaded"
}

install() {
  check_markers "$HOME/.claude/CLAUDE.md"
  check_markers "$HOME/.codex/AGENTS.md"
  do_ mkdir -p "$DATA" "$BACKUPS" "$BIN_DIR" "$HOME/.config/baton"
  if [ -f "$REPO/web/package.json" ] && command -v npm >/dev/null 2>&1 && [ -z "${BATON_SKIP_UI:-}" ]; then
    do_ make -C "$REPO" ui >/dev/null
  fi
  do_ env CGO_ENABLED=0 go build -C "$REPO" -trimpath \
    -ldflags "-s -w -X main.version=$(git -C "$REPO" describe --always --dirty 2>/dev/null || echo dev)" -o "$BIN" ./cmd/baton
  [ "$DRY" = 1 ] || say "built $BIN"

  for d in "$REPO"/kit/skills/*/; do
    n="$(basename "$d")"
    link "${d%/}" "$HOME/.claude/skills/$n"
    link "${d%/}" "$HOME/.codex/skills/$n"
  done
  for f in "$REPO"/kit/claude/agents/*.md; do link "$f" "$HOME/.claude/agents/$(basename "$f")"; done
  for f in "$REPO"/kit/codex/agents/*.toml; do link "$f" "$HOME/.codex/agents/$(basename "$f")"; done

  put_block "$HOME/.claude/CLAUDE.md"
  put_block "$HOME/.codex/AGENTS.md"
  claude_mcp
  codex_mcp
  claude_hooks

  if [ "$DRY" = 0 ]; then
    "$BIN" scan
    "$BIN" brain autolink || true
    "$BIN" ingest || true
  fi
  [ -n "${BATON_SKIP_LAUNCHD:-}" ] || { plist com.baton.serve; plist com.baton.weekly; }
  say "done. Open http://127.0.0.1:7420 and run: baton doctor"
}

uninstall() {
  [ -f "$MANIFEST" ] || { say "nothing to uninstall (no manifest)"; return 0; }
  tac "$MANIFEST" 2>/dev/null >"$MANIFEST.rev" || tail -r "$MANIFEST" >"$MANIFEST.rev"
  # Check every block file first so an unbalanced one aborts before anything changes.
  while read -r kind a _; do
    if [ "$kind" = block ]; then check_markers "$a"; fi
  done <"$MANIFEST.rev"
  while read -r kind a b; do
    case "$kind" in
      link) [ -L "$a" ] && rm "$a" && say "removed $a" ;;
      block) if [ -f "$a" ]; then t="$(mktemp)"; strip_block "$a" | trim_trailing_blank >"$t"; write_through "$t" "$a"; say "removed baton block from $a (backup: $b)"; fi ;;
      created) [ -f "$a" ] && [ ! -s "$a" ] && rm "$a" ;;
      codexmcp) if [ -f "$a" ]; then t="$(mktemp)"
                  # [mcp_servers.baton] and its subtables such as [mcp_servers.baton.env]
                  awk '/^\[mcp_servers\.baton(\.[^]]*)?\][ \t]*$/{skip=1;next} /^\[/{skip=0} !skip' "$a" | trim_trailing_blank >"$t"
                  write_through "$t" "$a"; say "removed baton MCP from $a (backup: $b)"; fi ;;
      claudehooks) if [ -x "$BIN" ]; then "$BIN" hooks uninstall </dev/null; else say "skip: $BIN missing, remove baton hooks from ~/.claude/settings.json by hand"; fi ;;
      claudemcp) command -v claude >/dev/null 2>&1 && claude mcp remove --scope user baton >/dev/null 2>&1 && say "removed Claude MCP" ;;
      plist) launchctl bootout "gui/$(id -u)/$(basename "$a" .plist)" >/dev/null 2>&1 || true; rm -f "$a"; say "removed $a" ;;
    esac
  done <"$MANIFEST.rev"
  rm -f "$MANIFEST" "$MANIFEST.rev"
  say "uninstalled (state in $DATA and the binary $BIN are kept)"
}

mkdir -p "$DATA" "$BACKUPS"
"$MODE"
