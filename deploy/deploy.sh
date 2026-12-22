#!/usr/bin/env bash
# Ship a new baton binary to the VM over Tailscale SSH, with rollback.
#
# Usage: deploy.sh [--dry-run] [--force] [--drain-wait MINUTES] <tailscale-host>
#   --dry-run  print every command instead of running it (the read-only arch probe
#              still runs, so the plan shows the right target)
#   --force    do not wait for running agent runs: the drain still stops new starts, but the
#              restart then interrupts what is running (Baton puts such a run back to Ready
#              once; a second interruption blocks it)
#   --drain-wait MINUTES  how long to wait for zero running runs after the drain is on
#              (default 10). When runs are still going after that, nothing is swapped, the
#              drain is turned off again and the deploy stops (run it later, or use --force)
#
# Environment (all optional):
#   BATON_DEPLOY_USER  ssh user, default root (installing into /usr/local/lib/baton and
#                      restarting the unit need root; user baton has no sudo). Any other
#                      user (for example ubuntu on Oracle Cloud) needs passwordless sudo:
#                      the binary is uploaded to that user's home and every command that
#                      needs root runs through `sudo -n`
#   BATON_PORT         port /healthz answers on, default 7420
#   BATON_SKIP_UI      set to skip `make ui` (the embedded UI must already be built)
#
# Steps: cross-build linux/<arch>, scp to baton.new (non-root: upload, then sudo install),
# check it runs, turn the drain on with `baton.new drain on` (no new run starts; the dispatcher,
# routines, the autopilot and Telegram /run honour it) and wait until `baton.new drain status`
# says running=0 (a first deploy has no database yet: no drain), copy the database (VACUUM INTO state.sqlite.pre-deploy-<time>, as user
# baton), swap atomically keeping baton.prev, restart (baton-runner first when it is
# installed: it runs the same binary; its units are enabled again), poll /healthz for 30 s.
# Then the runner unit, when installed, is checked to be running with the memory and pids
# controllers on for the runs (a warning, never a rollback). After a deploy that answers /healthz, baton-health.timer (installed by bootstrap.sh) is
# enabled when the unit exists: the new binary has `baton health`. A rollback leaves it as it
# is (an older binary without `baton health` makes that unit fail; it only logs).
# The drain is turned off again after a deploy that answers /healthz and after a rollback (also when
# the deploy stops before the swap): a stuck drain would stop every agent. The off step uses the
# binary now installed and, when it has no `drain` command (an old baton.prev), sets the setting in the
# database directly.
# Rollback: any failure after the swap puts baton.prev back and restarts (EXIT trap).
# When the new binary has been started (it may have migrated the database), baton is
# stopped first, its database is kept as state.sqlite.failed-deploy-<time> and the
# pre-deploy copy is put back. With the runner unit installed, a baton.prev that fails
# `baton runner --check-features` (from before the three-user runner: under that unit its
# agents would hold CAP_SETUID/CAP_SETGID) is never started as the runner: baton-runner and
# its socket are stopped and disabled before the swap and the manual steps are printed.
# Nothing deploys by itself; no secret is read or sent.
set -euo pipefail

REPO="$(cd "$(dirname "$0")/.." && pwd)"
LIB=/usr/local/lib/baton
SRV=/srv/baton
USER_="${BATON_DEPLOY_USER:-root}"
PORT="${BATON_PORT:-7420}"
HEALTH_SECONDS=30
# Restart the runner (same binary; a VM bootstrapped before agent isolation has no
# runner unit yet), then Baton. The runner's units are enabled again first: a rollback to
# a binary without the runner's features disabled them, and this binary has passed
# `baton runner --check-features` (checked before the swap whenever the unit exists).
# reset-failed first: a unit that ran into its start limit (a crash loop, StartLimitBurst in
# the unit) refuses `systemctl restart` until its failed state and start counter are reset;
# it errors for a unit that does not exist, which is fine.
RESTART="systemctl reset-failed baton baton-runner >/dev/null 2>&1 || true; { ! systemctl cat baton-runner.service >/dev/null 2>&1 || { systemctl enable --now baton-runner.socket && systemctl enable baton-runner.service && systemctl restart baton-runner; }; } && systemctl restart baton"
DRY=0
FORCE=0
DRAIN_MIN=10
# Seconds between two looks at the running runs (tests set it to 0).
DRAIN_POLL="${BATON_DRAIN_POLL:-10}"
[[ "$DRAIN_POLL" =~ ^[0-9]{1,4}$ ]] || { echo "error: BATON_DRAIN_POLL must be a number of seconds" >&2; exit 2; }
DRAINED=0 # the drain was turned on by this script and is not off yet
HOST=""
USAGE="usage: $0 [--dry-run] [--force] [--drain-wait MINUTES] <tailscale-host>"

while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) DRY=1 ;;
    --force) FORCE=1 ;;
    --drain-wait)
      [ $# -ge 2 ] && [[ "$2" =~ ^[0-9]{1,4}$ ]] || { echo "$USAGE" >&2; exit 2; }
      DRAIN_MIN="$2"; shift ;;
    -*) echo "$USAGE" >&2; exit 2 ;;
    *) [ -z "$HOST" ] || { echo "$USAGE" >&2; exit 2; }; HOST="$1" ;;
  esac
  shift
done
[ -n "$HOST" ] || { echo "$USAGE" >&2; exit 2; }
# The host ends up in an ssh argument: letters, digits, dots, dashes only.
[[ "$HOST" =~ ^[A-Za-z0-9][A-Za-z0-9.-]*$ ]] || { echo "error: bad host name '$HOST'" >&2; exit 2; }
TARGET="$USER_@$HOST"
TS="$(date +%Y%m%d-%H%M%S)"
DB_COPY="state.sqlite.pre-deploy-$TS"
STAGE=before-swap # before-swap, swapped, restarted: how far the VM has changed
ROLLED=0

say() { printf '%s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }
do_() {
  if [ "$DRY" = 1 ]; then printf 'would:'; printf ' %q' "$@"; printf '\n'; else "$@"; fi
}
remote() { # remote <command string>: one remote shell command
  if [ "$DRY" = 1 ]; then printf "would: ssh -o BatchMode=yes %s '%s'\n" "$TARGET" "$1"; else ssh -o BatchMode=yes "$TARGET" "$1"; fi
}

# sq <string>: the string as one single-quoted shell word.
sq() { printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")"; }

# rootremote <command string>: like remote, but as root. Root logins run it as is; any
# other user runs it through `sudo -n` (never prompts, fails when sudo needs a password).
rootremote() {
  if [ "$USER_" = root ]; then remote "$1"; else remote "sudo -n sh -c $(sq "$1")"; fi
}

# batonremote <command string>: run it as user baton. Root never writes below /srv/baton
# (agents can plant links there), so the database files are handled as baton.
batonremote() { rootremote "runuser -u baton -- sh -c $(sq "umask 077 && cd $SRV && $1")"; }

# baton_cli <binary> <args>: run a baton subcommand as user baton with its own HOME (the config and the
# database are the service's), printing what it prints.
baton_cli() { batonremote "HOME=$SRV $LIB/$1 $2"; }

# drain_running <binary>: the number of running runs from `drain status`, or nothing when it cannot be read.
drain_running() {
  local out
  out="$(baton_cli "$1" "drain status" 2>/dev/null)" || return 1
  sed -n 's/.*running=\([0-9][0-9]*\).*/\1/p' <<<"$out" | head -1
}

# have_database: whether state.sqlite exists on the host (a dry run assumes it does, to show the whole plan).
# The test exits 1 for a missing file; anything else (ssh or sudo failing) stops the deploy.
have_database() {
  local rc=0
  [ "$DRY" = 1 ] && return 0
  batonremote "test -e state.sqlite" || rc=$?
  case "$rc" in
    0) return 0 ;;
    1) return 1 ;;
    *) rootremote "rm -f $LIB/baton.new" || true; die "could not look for the database on the VM (exit $rc); nothing was swapped" ;;
  esac
}

# drain_on: stop new starts and wait for the running runs. The new binary does it (the old one may not
# know the command); a Baton that predates the drain ignores the setting, which the wait then shows.
drain_on() {
  local waited=0 limit=$((DRAIN_MIN * 60)) n=""
  if [ "$DRY" = 1 ]; then
    baton_cli baton.new "drain on"
    if [ "$FORCE" = 1 ]; then say "would: not wait for running runs (--force)"; else say "would: wait up to $DRAIN_MIN min for running=0 (baton.new drain status)"; fi
    return 0
  fi
  if baton_cli baton.new "drain on" >/dev/null; then DRAINED=1; else
    if [ "$FORCE" = 1 ]; then say "warning: could not turn the drain on; going on because of --force" >&2; return 0; fi
    return 1
  fi
  if [ "$FORCE" = 1 ]; then say "drain is on; not waiting for running runs (--force): the restart interrupts them (each is put back to Ready once)"; return 0; fi
  while :; do
    n="$(drain_running baton.new || true)"
    if [ "$n" = 0 ]; then say "drain: no run is running"; return 0; fi
    if [ "$waited" -ge "$limit" ]; then return 2; fi
    [ -z "$n" ] || say "drain: $n run(s) still running, waiting (up to $DRAIN_MIN min)"
    sleep "$DRAIN_POLL"
    waited=$((waited + (DRAIN_POLL > 0 ? DRAIN_POLL : 1))) # a poll of 0 (tests) still counts, so the wait stays bounded
  done
}

# drain_off: let runs start again. The installed binary does it; one without the command (an old baton.prev)
# gets the setting changed in the database directly.
drain_off() {
  [ "$DRY" = 1 ] && { baton_cli baton "drain off"; return 0; }
  [ "$DRAINED" = 1 ] || return 0
  if baton_cli baton "drain off" >/dev/null 2>&1 || batonremote "sqlite3 -cmd '.timeout 10000' state.sqlite \"UPDATE settings SET value = 'false' WHERE key = 'drain'\""; then
    DRAINED=0
    say "drain is off: agent runs start again"
  else
    say "WARNING: could not turn the drain off: run 'baton drain off' on the VM (as user baton), or no agent will start" >&2
  fi
}

# runner_ready: after a deploy that answers /healthz, the runner unit (when installed) must be
# running and its cgroup must have the memory and pids controllers on for the runs (the per-run
# limits of T-55 need them): a runner that is down, or without them, means agents run unlimited or
# not at all while /healthz stays green. Output: nothing = fine or no runner unit; else the reason.
# Polls up to 10 s (the unit was restarted a moment ago).
runner_ready() {
  # shellcheck disable=SC2016  # evaluated on the VM, not here
  rootremote 'systemctl cat baton-runner.service >/dev/null 2>&1 || exit 0
    for i in 1 2 3 4 5 6 7 8 9 10; do systemctl is-active --quiet baton-runner && break; sleep 1; done
    systemctl is-active --quiet baton-runner || { echo "baton-runner is not running"; exit 0; }
    cg=/sys/fs/cgroup$(systemctl show -p ControlGroup --value baton-runner)
    on=$(cat "$cg/cgroup.subtree_control" 2>/dev/null)
    for c in memory pids; do
      case " $on " in *" $c "*) ;; *) echo "the runner cgroup has no $c controller for the runs (subtree_control: ${on:-unreadable})" ;; esac
    done; exit 0' 2>/dev/null || echo "could not check the runner over ssh"
}

# Poll /healthz on the VM for up to $HEALTH_SECONDS.
healthy() {
  remote "for i in \$(seq 1 $HEALTH_SECONDS); do curl -fsS -m 2 -o /dev/null http://127.0.0.1:$PORT/healthz && exit 0; sleep 1; done; exit 1"
}

probe_arch() {
  local m
  if m="$(ssh -o BatchMode=yes "$TARGET" uname -m 2>/dev/null)"; then
    :
  elif [ "$DRY" = 1 ]; then
    say "note: could not reach $TARGET to detect the architecture; assuming x86_64"
    m=x86_64
  else
    die "cannot reach $TARGET over ssh"
  fi
  case "$m" in
    x86_64) ARCH=amd64 ;;
    aarch64|arm64) ARCH=arm64 ;;
    *) die "unsupported VM architecture '$m'" ;;
  esac
}

# prev_runner_state prints how baton.prev may run under the installed runner unit:
#   no-runner  the VM has no runner unit
#   ok         baton.prev passes `baton runner --check-features`
#   legacy     a three-user runner from before that flag: it drops the capabilities, but the
#              unit's ExecStartPre refuses it
#   old        from before the three-user runner, or the probe failed: under the unit every
#              agent would hold CAP_SETUID and CAP_SETGID
# Every baton rejects an unknown `runner` flag before doing anything, so the probe is safe.
prev_runner_state() {
  local out
  out="$(rootremote "if ! systemctl cat baton-runner.service >/dev/null 2>&1; then echo no-runner; elif $LIB/baton.prev runner --check-features >/dev/null 2>&1; then echo ok; elif grep -qa 'runner: clear ambient capabilities' $LIB/baton.prev; then echo legacy; else echo old; fi" 2>/dev/null)" || out=old
  case "$out" in no-runner|ok|legacy) printf '%s' "$out" ;; *) printf old ;; esac
}

# runner_steps <legacy|old>: what the owner can do while baton-runner stays disabled.
runner_steps() {
  local d=/etc/systemd/system/baton-runner.service.d
  if [ "$1" = legacy ]; then
    say "baton.prev drops its capabilities but predates 'baton runner --check-features', which baton-runner.service" \
      "now runs first. Agents cannot run until you deploy a fixed version, or allow baton.prev, as root on the VM:"
    say "  mkdir -p $d && printf '[Service]\nExecStartPre=\n' >$d/rollback.conf"
  else
    say "baton.prev predates the three-user runner: under the current baton-runner unit every agent would hold" \
      "CAP_SETUID and CAP_SETGID. Agents cannot run until you deploy a fixed version, or run the old runner the old" \
      "way (deploy/README.md, Agent isolation, Apply on the existing VM), as root on the VM:"
    say "  mkdir -p $d && printf '[Service]\nUser=baton-agent\nGroup=baton-agent\nCapabilityBoundingSet=\nAmbientCapabilities=\nStateDirectory=\nExecStartPre=\n' >$d/rollback.conf"
    say "  chown -R baton-agent:baton-agent /srv/agent"
  fi
  say "  systemctl daemon-reload && systemctl enable --now baton-runner.socket baton-runner"
  say "Remove $d/rollback.conf (then systemctl daemon-reload) before the next deploy."
}

# rollback puts baton.prev back and restarts; after a restart it also restores the
# pre-deploy database copy while baton is stopped. A baton.prev that must not run as the
# runner (prev_runner_state legacy or old) gets the runner stopped and disabled first.
rollback() {
  local runner
  ROLLED=1
  if ! remote "[ -e $LIB/baton.prev ]"; then
    say "no baton.prev to roll back to (first deploy): check 'journalctl -u baton' on the VM" >&2
    return 1
  fi
  runner="$(prev_runner_state)"
  if [ "$runner" = legacy ] || [ "$runner" = old ]; then
    # Before the swap: the runner restarts on failure and must never run baton.prev.
    if rootremote "systemctl disable --now baton-runner.socket baton-runner.service"; then
      say "baton.prev must not run as the runner: baton-runner.socket and baton-runner are stopped and disabled" >&2
    else
      say "could not stop baton-runner: stop it on the VM at once (systemctl disable --now baton-runner.socket baton-runner)" >&2
    fi
  fi
  if [ "$STAGE" = restarted ]; then
    if rootremote "systemctl stop baton"; then
      if batonremote "if [ -e $DB_COPY ]; then for s in '' -wal -shm; do if [ -e state.sqlite\$s ]; then mv -f state.sqlite\$s state.sqlite.failed-deploy-$TS\$s; fi; done && cp $DB_COPY state.sqlite; fi"; then
        say "database: $DB_COPY put back (if there was one); the new version's database is kept as state.sqlite.failed-deploy-$TS" >&2
      else
        say "could not put $DB_COPY back: check $SRV on the VM" >&2
      fi
    else
      say "could not stop baton; the database was not restored (copy: /srv/baton/$DB_COPY)" >&2
    fi
  fi
  rootremote "cd $LIB && ln -f baton.prev baton.new && mv -f baton.new baton" || { say "could not put baton.prev back" >&2; return 1; }
  case "$runner" in
    legacy|old) rootremote "systemctl restart baton" || true; runner_steps "$runner" >&2 ;;
    *) rootremote "$RESTART" || true ;;
  esac
  if healthy; then
    say "rolled back to baton.prev; the previous version is serving again" >&2
    drain_off >&2
  else
    say "rollback binary also failed /healthz: check 'journalctl -u baton' on the VM" >&2
  fi
}

on_exit() {
  local rc=$?
  set +e
  if [ "$rc" != 0 ] && [ "$ROLLED" = 0 ] && [ "$STAGE" != before-swap ]; then
    say "deploy failed after the swap; rolling back" >&2
    rollback
  fi
  if [ "$rc" != 0 ] && [ "$STAGE" = before-swap ] && [ "$DRAINED" = 1 ]; then
    drain_off >&2 # the deploy stopped before the swap: runs start again on the version that serves
  fi
  [ "$DRY" = 1 ] || rm -rf "$OUT_DIR"
  exit "$rc"
}

main() {
  probe_arch
  say "deploy: $TARGET linux/$ARCH$([ "$DRY" = 1 ] && printf ' (dry run)')"

  local version
  if [ "$DRY" = 1 ]; then OUT_DIR=/tmp/baton-deploy.XXXXXX; else
    OUT_DIR="$(mktemp -d /tmp/baton-deploy.XXXXXX)"
    trap on_exit EXIT
  fi
  version="$(git -C "$REPO" describe --always --dirty 2>/dev/null || echo dev)"

  if [ -f "$REPO/web/package.json" ] && [ -z "${BATON_SKIP_UI:-}" ]; then
    do_ make -C "$REPO" ui
  fi
  do_ env CGO_ENABLED=0 GOOS=linux "GOARCH=$ARCH" go build -C "$REPO" -trimpath \
    -ldflags "-s -w -X main.version=$version" -o "$OUT_DIR/baton" ./cmd/baton
  if [ "$USER_" = root ]; then
    do_ scp -q -o BatchMode=yes "$OUT_DIR/baton" "$TARGET:$LIB/baton.new"
  else
    # The user cannot write into $LIB: upload to its home, then install as root.
    do_ scp -q -o BatchMode=yes "$OUT_DIR/baton" "$TARGET:baton.upload"
    remote "sudo -n install -m 0644 -o root -g root baton.upload $LIB/baton.new && rm -f baton.upload" \
      || { remote "rm -f baton.upload" || true; die "could not install the upload into $LIB (sudo -n failed?)"; }
  fi

  # Refuse a binary that does not even start (wrong architecture, truncated upload) or, with
  # the runner unit installed, lacks the runner's features (its ExecStartPre would refuse it).
  rootremote "chmod 0755 $LIB/baton.new && $LIB/baton.new version && { ! systemctl cat baton-runner.service >/dev/null 2>&1 || $LIB/baton.new runner --check-features; }" \
    || { rootremote "rm -f $LIB/baton.new" || true; die "uploaded binary does not run or fails 'baton runner --check-features'; nothing was swapped"; }

  # Stop new starts and let the running runs finish before anything changes (--force: no wait).
  # The first deploy (a fresh VM, a restore) has no database yet: nothing runs, so there is nothing to
  # drain (the new Baton creates the database on its first start). `drain` would fail there, and
  # DRAINED stays 0, so the drain-off at the end is a no-op.
  if have_database; then
    drain_on || {
      rc=$?
      rootremote "rm -f $LIB/baton.new" || true
      if [ "$rc" = 2 ]; then
        die "runs are still running after ${DRAIN_MIN} min; nothing was swapped and the drain is off again (deploy later, wait longer with --drain-wait, or use --force)"
      fi
      die "could not turn the drain on with baton.new ('baton drain on' as user baton); nothing was swapped (--force deploys anyway)"
    }
  else
    say "no database yet, nothing to drain"
  fi

  # A consistent copy of the database while the old version still serves, before the new
  # one can migrate it. The first deploy has no database yet.
  batonremote "if [ -e state.sqlite ]; then sqlite3 -cmd '.timeout 10000' state.sqlite \"VACUUM INTO '$DB_COPY'\"; fi" \
    || { rootremote "rm -f $LIB/baton.new" || true; die "could not copy the database to $SRV/$DB_COPY; nothing was swapped"; }

  # Atomic swap: hard-link the current binary as baton.prev, then rename baton.new over baton.
  rootremote "cd $LIB && { [ ! -e baton ] || ln -f baton baton.prev; } && mv -f baton.new baton"
  STAGE=swapped
  rootremote "$LIB/credentials-dropin.sh >/dev/null && systemctl daemon-reload"
  STAGE=restarted
  rootremote "$RESTART"

  if healthy; then
    say "deployed $version: /healthz answers (database copy before the deploy: $SRV/$DB_COPY)"
    drain_off
    # Alerts and health checks (deploy/README.md, Alerts): the timer needs the units from bootstrap.sh.
    rootremote "! systemctl cat baton-health.timer >/dev/null 2>&1 || systemctl enable --now baton-health.timer" \
      || say "note: could not enable baton-health.timer; run 'systemctl enable --now baton-health.timer' on the VM" >&2
    # Not a rollback reason (Baton serves), but agents cannot run, or run without limits: say so loudly.
    runner_problem="$(runner_ready)"
    if [ -n "$runner_problem" ]; then
      say "WARNING: $runner_problem. /healthz is fine, but agent runs are affected; check 'systemctl status baton-runner' and 'journalctl -u baton-runner' on the VM" >&2
    fi
    return 0
  fi

  say "deploy failed: /healthz did not answer within ${HEALTH_SECONDS}s; rolling back" >&2
  rollback || true
  return 1
}

main
