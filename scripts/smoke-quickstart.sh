#!/usr/bin/env bash
# Runs the first steps of docs/quickstart.md against a built binary in a throw-away HOME: doctor, demo,
# list, and serve answering on 127.0.0.1 with the embedded UI. CI runs it on Linux and macOS.
#
#   scripts/smoke-quickstart.sh bin/baton [port]
set -euo pipefail

bin="${1:?usage: $0 <baton binary> [port]}"
port="${2:-7497}"
bin="$(cd "$(dirname "$bin")" && pwd)/$(basename "$bin")"

HOME="$(mktemp -d)"
export HOME
unset XDG_CONFIG_HOME XDG_DATA_HOME
pid=""
cleanup() {
  [ -z "$pid" ] || kill "$pid" 2> /dev/null || true
  rm -rf "$HOME"
}
trap cleanup EXIT

step() { printf '== %s\n' "$*"; }

step "baton version"
"$bin" version

step "baton doctor (warnings about the optional integration are expected)"
"$bin" doctor || true

step "baton demo"
"$bin" demo
test -f "$HOME/baton-demo/BACKLOG.md"

step "baton list"
listed="$("$bin" list --project baton-demo)"
grep -q "T-" <<< "$listed"

step "baton serve on 127.0.0.1:$port"
"$bin" serve --port "$port" > "$HOME/serve.log" 2>&1 &
pid=$!
for _ in $(seq 1 50); do
  if curl -fsS "http://127.0.0.1:$port/" -o "$HOME/index.html" 2> /dev/null; then break; fi
  kill -0 "$pid" 2> /dev/null || { cat "$HOME/serve.log" >&2; echo "baton serve exited" >&2; exit 1; }
  sleep 0.3
done
grep -qi "<html" "$HOME/index.html" || { cat "$HOME/serve.log" >&2; echo "the UI did not answer" >&2; exit 1; }
curl -fsS "http://127.0.0.1:$port/api/v1/health" > /dev/null 2>&1 || true
grep -q "127.0.0.1:$port" "$HOME/serve.log"

step "ok"
