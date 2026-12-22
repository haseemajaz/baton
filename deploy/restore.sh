#!/usr/bin/env bash
# Scripts run as user baton are single-quoted and get their values as "$1"...:
# shellcheck disable=SC2016
# Restore a Baton backup (state.sqlite and credentials) made by `baton backup`.
#
# Usage: restore.sh [--dry-run] --identity FILE [--scratch DIR] [--extras DIR] [--expect-extras] BACKUP.age
#   --identity FILE  age identity (private key) file; only the path is passed on, the
#                    key is never put in argv or the environment
#   --scratch DIR    drill mode: unpack into DIR, check integrity and list what is
#                    inside, touch nothing else (no service, no /srv/baton, no /etc)
#   --extras DIR     also copy config/config.toml and the syncthing/ identity files of the
#                    backup into DIR (0700), for placing by hand: the restore itself puts back
#                    only the database and the credentials
#   --expect-extras  drill: fail when the backup has no config/config.toml or no Syncthing
#                    identity (backups made before T-55 have none)
#   --dry-run        print every command instead of running it
#
# Real restore (as root, on a bootstrapped VM): decrypt into a 0700 temp dir, verify
# the database, copy the credentials dir to /etc/baton/credentials.pre-restore-<time>
# (root, 0700), stop baton, move state.sqlite with its -wal and -shm to
# state.sqlite.pre-restore-<time>{,-wal,-shm}, write the DB and credentials, regenerate
# the credential drop-ins, start baton and wait for /healthz. Any failure after the stop
# puts the previous DB and credentials back (the restored ones are kept as
# *.failed-restore-<time>) and starts baton again. The temp dir with the plaintext is
# removed on every exit path.
#
# Files below /srv/baton are written by user baton (runuser), never by root: agents can
# write there and could plant links. The same goes for files inside the credentials dir,
# which user baton owns.
set -euo pipefail

SRV="${BATON_SRV:-/srv/baton}"
CRED_DIR="${BATON_CRED_DIR:-/etc/baton/credentials}"
LIB="${BATON_LIB:-/usr/local/lib/baton}"
PORT="${BATON_PORT:-7420}"
HEALTH_SECONDS="${BATON_HEALTH_SECONDS:-30}"
TS="$(date +%Y%m%d-%H%M%S)"
CRED_COPY="$CRED_DIR.pre-restore-$TS"
STOPPED=0
ROLLED=0
DRY=0
IDENTITY=""
SCRATCH=""
EXTRAS=""
EXPECT_EXTRAS=0
BACKUP=""

usage() { echo "usage: $0 [--dry-run] --identity FILE [--scratch DIR] [--extras DIR] [--expect-extras] BACKUP.age" >&2; exit 2; }
while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) DRY=1 ;;
    --identity) shift; IDENTITY="${1:-}" ;;
    --scratch) shift; SCRATCH="${1:-}" ;;
    --extras) shift; EXTRAS="${1:-}" ;;
    --expect-extras) EXPECT_EXTRAS=1 ;;
    -*) usage ;;
    *) [ -z "$BACKUP" ] || usage; BACKUP="$1" ;;
  esac
  shift
done
[ -n "$BACKUP" ] && [ -n "$IDENTITY" ] || usage

say() { printf '%s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }
do_() {
  if [ "$DRY" = 1 ]; then printf 'would:'; printf ' %q' "$@"; printf '\n'; else "$@"; fi
}

if [ "$DRY" = 0 ]; then
  [ -f "$BACKUP" ] || die "backup $BACKUP not found"
  [ -f "$IDENTITY" ] || die "identity file $IDENTITY not found"
  [ -n "$SCRATCH" ] || [ "$(id -u)" = 0 ] || die "run as root (or use --scratch DIR for a drill)"
fi

# Where the plaintext goes: the scratch dir, or a fresh 0700 temp dir.
if [ -n "$SCRATCH" ]; then
  WORK="$SCRATCH"
  do_ install -d -m 0700 "$WORK"
elif [ "$DRY" = 1 ]; then
  WORK=/tmp/baton-restore.XXXXXX
else
  WORK="$(mktemp -d /tmp/baton-restore.XXXXXX)"
  trap on_exit EXIT
fi

check_db() { # check_db <file>
  local r
  r="$(sqlite3 "$1" 'PRAGMA integrity_check;')" || die "sqlite3 could not open $1"
  [ "$r" = ok ] || die "integrity_check failed: $r"
}

unpack() {
  if [ "$DRY" = 1 ]; then
    say "would: age -d -i $IDENTITY $BACKUP | tar -xf - -C $WORK"
    say "would: sqlite3 $WORK/state.sqlite 'PRAGMA integrity_check;'"
    return 0
  fi
  age -d -i "$IDENTITY" "$BACKUP" | tar -xf - -C "$WORK"
  [ -f "$WORK/state.sqlite" ] || die "backup has no state.sqlite"
  check_db "$WORK/state.sqlite"
}

cred_files() { # prints the credential files in the unpacked archive, validating names
  local f
  for f in "$WORK"/credentials/*; do
    [ -f "$f" ] && [ ! -L "$f" ] || continue
    [[ "$(basename "$f")" =~ ^[a-z0-9-]+$ ]] || die "unexpected credential name $(basename "$f") in the backup"
    printf '%s\n' "$f"
  done
}

wait_healthy() {
  for _ in $(seq 1 "$HEALTH_SECONDS"); do
    if curl -fsS -m 2 -o /dev/null "http://127.0.0.1:$PORT/healthz"; then return 0; fi
    sleep 1
  done
  return 1
}

# extras_check: report whether the backup carries config.toml and the Syncthing identity
# (names only, never contents); with --expect-extras a missing one is an error.
extras_check() {
  local missing=0 f
  if [ -s "$WORK/config/config.toml" ] && [ ! -L "$WORK/config/config.toml" ]; then say "config.toml: present"; else say "config.toml: absent"; missing=1; fi
  for f in cert.pem key.pem; do
    if [ -s "$WORK/syncthing/$f" ] && [ ! -L "$WORK/syncthing/$f" ]; then say "syncthing/$f: present"; else say "syncthing/$f: absent"; missing=1; fi
  done
  if [ "$EXPECT_EXTRAS" = 1 ] && [ "$missing" = 1 ]; then die "the backup lacks config.toml or the Syncthing identity"; fi
  return 0
}

# copy_extras: --extras DIR gets config/ and syncthing/ from the unpacked backup (regular files only).
copy_extras() {
  [ -n "$EXTRAS" ] || return 0
  if [ "$DRY" = 1 ]; then
    say "would: copy config/ and syncthing/ of the backup into $EXTRAS (mode 0700)"
    return 0
  fi
  install -d -m 0700 "$EXTRAS"
  local d f
  for d in config syncthing; do
    [ -d "$WORK/$d" ] || continue
    install -d -m 0700 "$EXTRAS/$d"
    for f in "$WORK/$d"/*; do
      [ -f "$f" ] && [ ! -L "$f" ] || continue
      [[ "$(basename "$f")" =~ ^[A-Za-z0-9._-]+$ ]] || die "unexpected file name $(basename "$f") in the backup"
      install -m 0600 "$f" "$EXTRAS/$d/$(basename "$f")"
    done
  done
  say "config and Syncthing files are in $EXTRAS; place them by hand (config.toml under /srv/baton/.config/baton/, cert.pem, key.pem and config.xml under /srv/baton/.config/syncthing/ while syncthing@baton is stopped), then delete the directory"
}

drill() {
  unpack
  [ "$DRY" = 1 ] && return 0
  say "unpacked into $WORK (mode 0700; delete it when done)"
  local tables
  tables="$(sqlite3 "$WORK/state.sqlite" "SELECT count(*) FROM sqlite_master WHERE type='table'")"
  # A database that opens but holds no schema (an empty file) is not a backup.
  [ "$(sqlite3 "$WORK/state.sqlite" "SELECT count(*) FROM sqlite_master WHERE name='goose_db_version'")" = 1 ] || die "the database has no migration table: not a Baton database"
  say "integrity_check: ok; tables: $tables"
  say "credentials in the backup:"
  cred_files | while IFS= read -r f; do say "  $(basename "$f")"; done
  extras_check
  copy_extras
}

as_baton() { do_ runuser -u baton -- sh -c "$@"; } # as_baton <script> sh <arg...>

# baton_write <dest> <src>: user baton writes dest (0600) from src, which only root can
# read, through stdin and a rename.
baton_write() {
  if [ "$DRY" = 1 ]; then say "would: write $1 as user baton from $2 (mode 0600)"; return 0; fi
  runuser -u baton -- sh -c 'umask 077 && cat >"$1.restore-tmp" && mv -f "$1.restore-tmp" "$1"' sh "$1" <"$2"
}

# move_db <from-suffix> <to-suffix>: as user baton, rename state.sqlite<from> and its
# -wal and -shm to state.sqlite<to>, -wal, -shm; files that do not exist are skipped.
move_db() {
  if [ "$DRY" = 1 ]; then say "would: as user baton, rename $SRV/state.sqlite$1{,-wal,-shm} to state.sqlite$2{,-wal,-shm}"; return 0; fi
  as_baton 'cd "$1" && for s in "" -wal -shm; do if [ -e "state.sqlite$2$s" ] || [ -L "state.sqlite$2$s" ]; then mv -f "state.sqlite$2$s" "state.sqlite$3$s"; fi; done' \
    sh "$SRV" "$1" "$2"
}

# rollback: after a failure past the stop, put the previous DB and credentials back
# and start baton. The restored ones are kept as *.failed-restore-<time>.
rollback() {
  ROLLED=1
  say "restore failed; putting the previous database and credentials back" >&2
  systemctl stop baton || true
  move_db "" ".failed-restore-$TS" || say "could not move the restored database aside" >&2
  move_db ".pre-restore-$TS" "" || say "could not move the previous database back (state.sqlite.pre-restore-$TS)" >&2
  if [ -d "$CRED_COPY" ]; then
    if mv "$CRED_DIR" "$CRED_DIR.failed-restore-$TS" && chown root:root "$CRED_DIR.failed-restore-$TS" \
      && mv "$CRED_COPY" "$CRED_DIR" && chown baton:baton "$CRED_DIR" && chmod 0700 "$CRED_DIR"; then
      :
    else
      say "could not put the credentials back from $CRED_COPY" >&2
    fi
  fi
  "$LIB/credentials-dropin.sh" || say "credentials-dropin.sh failed; run it by hand" >&2
  systemctl daemon-reload || true
  systemctl start baton || true
  say "rolled back: the previous database and credentials are in place and baton was started;" >&2
  say "the restored ones are kept as $SRV/state.sqlite.failed-restore-$TS and $CRED_DIR.failed-restore-$TS" >&2
}

on_exit() {
  local rc=$?
  set +e
  if [ "$rc" != 0 ] && [ "$STOPPED" = 1 ] && [ "$ROLLED" = 0 ]; then rollback; fi
  rm -rf "$WORK"
  exit "$rc"
}

restore() {
  unpack
  copy_extras
  local creds f
  [ ! -L "$SRV" ] || die "$SRV is a symlink; refusing"
  # The credentials first, while baton still runs: a root-only copy (links stay links).
  if [ "$DRY" = 1 ] || [ -d "$CRED_DIR" ]; then
    do_ cp -a "$CRED_DIR" "$CRED_COPY"
    do_ chown root:root "$CRED_COPY"
    do_ chmod 0700 "$CRED_COPY"
  fi
  [ "$DRY" = 1 ] || STOPPED=1
  do_ systemctl stop baton
  # The current DB with its WAL and shared-memory files, together, so the copy stays openable.
  move_db "" ".pre-restore-$TS"
  baton_write "$SRV/state.sqlite" "$WORK/state.sqlite"
  do_ install -d -o baton -g baton -m 0700 "$CRED_DIR"
  if [ "$DRY" = 1 ]; then
    say "would: write every credentials/<name> from the backup into $CRED_DIR as user baton (mode 0600)"
  else
    creds="$(cred_files)"
    while IFS= read -r f; do
      [ -n "$f" ] || continue
      baton_write "$CRED_DIR/$(basename "$f")" "$f"
    done <<<"$creds"
  fi
  do_ "$LIB/credentials-dropin.sh"
  do_ systemctl daemon-reload
  do_ systemctl start baton
  if [ "$DRY" = 1 ]; then say "would: wait up to $HEALTH_SECONDS s for http://127.0.0.1:$PORT/healthz"; return 0; fi
  wait_healthy || die "/healthz did not answer within $HEALTH_SECONDS s: journalctl -u baton"
  say "restored; baton answers /healthz (previous DB kept as $SRV/state.sqlite.pre-restore-$TS, previous credentials as $CRED_COPY)"
}

if [ -n "$SCRATCH" ]; then drill; else restore; fi
