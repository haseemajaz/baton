#!/usr/bin/env bash
# Weekly backup check, run by baton-restore-drill.service as user baton.
#
# The backup private key is not on the VM (backup-key.sh keeps it in Vaultwarden), so what this
# can prove depends on whether a drill key is installed:
#
#   always (no key needed)
#     1. the newest archive in the backup dir is at most MAX_AGE_DAYS old, is an age file
#        (header and an X25519 recipient stanza) and is not much smaller than the one before it;
#     2. when the backup dir has an origin: the newest week branch of the remote has the same
#        commit as the local one (the archive is off the host), and, only when MAX_WEEKS is set,
#        no more than that many weekly branches exist (old weeks are being deleted: for a
#        VM with `[backup] prune_weeks` set; by default nothing is deleted and nothing is checked).
#   when the optional drill key is installed (credential file backup-drill-identity, mode 0600,
#   its public half set as credential backup-drill-recipient so that new backups are also
#   encrypted to it): restore.sh --scratch --expect-extras on the newest archive: it decrypts,
#   runs PRAGMA integrity_check, checks the migration table, the credentials, config.toml and
#   the Syncthing identity. The scratch dir is 0700 and removed on every exit path.
#
# On success it touches $BACKUPS/.restore-drill-ok (baton health alerts when that gets old);
# on failure it exits non-zero, which baton-alert@.service reports. Nothing here changes any
# service, the database or the credentials.
#
# Environment (defaults are the server layout): BATON_BACKUPS, BATON_DRILL_IDENTITY, BATON_RESTORE
# (path of restore.sh), BATON_DRILL_MAX_AGE_DAYS (3), BATON_DRILL_MAX_WEEKS (0 = no limit; set it to prune_weeks + 1 when pruning is on).
set -euo pipefail

BACKUPS="${BATON_BACKUPS:-/srv/baton/backups}"
IDENTITY="${BATON_DRILL_IDENTITY:-/etc/baton/credentials/backup-drill-identity}"
RESTORE="${BATON_RESTORE:-/usr/local/lib/baton/restore.sh}"
MAX_AGE_DAYS="${BATON_DRILL_MAX_AGE_DAYS:-3}"
MAX_WEEKS="${BATON_DRILL_MAX_WEEKS:-0}"
SCRATCH=""

say() { printf '%s\n' "$*"; }
die() { printf 'restore drill failed: %s\n' "$*" >&2; exit 1; }
cleanup() { [ -z "$SCRATCH" ] || rm -rf "$SCRATCH"; }
trap cleanup EXIT

# iso_week YYYY-MM-DD prints the ISO year and week, as the backup names its branches (GNU date, or BSD date for tests on a Mac).
iso_week() { date -u -d "$1" +%G-W%V 2>/dev/null || date -u -j -f %Y-%m-%d "$1" +%G-W%V; }

[ -d "$BACKUPS" ] || die "backup dir $BACKUPS does not exist"

# Archive names sort by time (baton-YYYYMMDD-HHMMSS.age).
ARCHIVES=()
while IFS= read -r f; do ARCHIVES+=("$f"); done < <(find "$BACKUPS" -maxdepth 1 -type f -name 'baton-[0-9]*-[0-9]*.age' | sort)
[ "${#ARCHIVES[@]}" -gt 0 ] || die "no backup archive in $BACKUPS"
NEWEST="${ARCHIVES[${#ARCHIVES[@]}-1]}"
say "newest archive: $(basename "$NEWEST")"

# 1. Age, format and size.
if [ -n "$(find "$NEWEST" -mtime +"$MAX_AGE_DAYS" -print)" ]; then die "$(basename "$NEWEST") is older than $MAX_AGE_DAYS days"; fi
[ "$(head -c 21 "$NEWEST")" = "age-encryption.org/v1" ] || die "$(basename "$NEWEST") is not an age file"
[ -n "$(head -c 1024 "$NEWEST" | LC_ALL=C grep -a -- '^-> X25519 ' || true)" ] || die "$(basename "$NEWEST") has no X25519 recipient stanza"
size() { wc -c <"$1" | tr -d ' '; }
SIZE="$(size "$NEWEST")"
[ "$SIZE" -ge 1024 ] || die "$(basename "$NEWEST") is only $SIZE bytes"
if [ "${#ARCHIVES[@]}" -gt 1 ]; then
  PREV="$(size "${ARCHIVES[${#ARCHIVES[@]}-2]}")"
  # Halved overnight means something was lost; growth is fine.
  [ "$((SIZE * 2))" -ge "$PREV" ] || die "$(basename "$NEWEST") ($SIZE bytes) is less than half the size of the one before it ($PREV bytes)"
fi
say "format and size: ok ($SIZE bytes)"

# 2. The off-host copy and the repo size guard.
if git -C "$BACKUPS" remote get-url origin >/dev/null 2>&1; then
  DAY="$(basename "$NEWEST" | sed -E 's/^baton-([0-9]{4})([0-9]{2})([0-9]{2})-.*/\1-\2-\3/')"
  WEEK="$(iso_week "$DAY")" || die "cannot work out the week of $DAY"
  BRANCH="backups-$WEEK"
  LOCAL="$(git -C "$BACKUPS" rev-parse -q --verify "refs/heads/$BRANCH" || true)"
  [ -n "$LOCAL" ] || die "no local branch $BRANCH: the newest archive was never committed"
  REMOTE_HEADS="$(GIT_TERMINAL_PROMPT=0 git -C "$BACKUPS" ls-remote --heads origin 'refs/heads/backups-*')" || die "cannot reach the backup remote"
  REMOTE="$(printf '%s\n' "$REMOTE_HEADS" | awk -v b="refs/heads/$BRANCH" '$2 == b {print $1}')"
  [ -n "$REMOTE" ] || die "the remote has no branch $BRANCH: the newest archive is only on this host"
  [ "$REMOTE" = "$LOCAL" ] || die "the remote's $BRANCH is at a different commit than the local one: the push is behind"
  N="$(printf '%s\n' "$REMOTE_HEADS" | grep -c . || true)"
  [ "$MAX_WEEKS" -eq 0 ] || [ "$N" -le "$MAX_WEEKS" ] || die "the remote has $N weekly backup branches (limit $MAX_WEEKS): old weeks are not being deleted"
  say "off-host copy: ok ($BRANCH on origin, $N weekly branches)"
else
  say "no origin in $BACKUPS: the off-host check is skipped"
fi

# 3. Decrypt and check, only with a drill key.
if [ -r "$IDENTITY" ]; then
  [ -x "$RESTORE" ] || die "$RESTORE is not executable"
  SCRATCH="$(mktemp -d /tmp/baton-drill.XXXXXX)"
  "$RESTORE" --identity "$IDENTITY" --scratch "$SCRATCH" --expect-extras "$NEWEST"
  say "decrypt and restore check: ok"
else
  say "no drill key ($IDENTITY): the decrypt step was skipped; do the manual drill in deploy/README.md after changes to the backup"
fi

touch "$BACKUPS/.restore-drill-ok"
say "restore drill passed"
