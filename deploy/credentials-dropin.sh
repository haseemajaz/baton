#!/usr/bin/env bash
# Remove the old LoadCredential drop-ins of baton.service and baton-backup.service.
#
# Baton (and `baton backup`) run as user baton, which owns /etc/baton/credentials and reads
# it directly, so no unit gets LoadCredential= any more: systemd reads those files as root at
# every start, and the credentials directory is writable by the internet-facing baton.service
# (secrets pasted in the UI), so a planted symlink would turn into a root file read.
# Kept under its old name because deploy.sh, restore.sh and bootstrap.sh run it as root.
# Idempotent; file contents are never read.
# Usage: credentials-dropin.sh [--dry-run]
set -euo pipefail

UNIT_DIR="${BATON_UNIT_DIR:-/etc/systemd/system}"
UNITS=(baton.service baton-backup.service)
DRY=0

for a in "$@"; do
  case "$a" in
    --dry-run) DRY=1 ;;
    *) echo "usage: $0 [--dry-run]" >&2; exit 2 ;;
  esac
done

say() { printf '%s\n' "$*"; }

changed=0
for u in "${UNITS[@]}"; do
  dst="$UNIT_DIR/$u.d/credentials.conf"
  if [ ! -e "$dst" ] && [ ! -L "$dst" ]; then
    say "ok: $u has no credentials drop-in"
    continue
  fi
  if [ "$DRY" = 1 ]; then
    say "would: remove $dst (no LoadCredential: Baton reads /etc/baton/credentials itself)"
    continue
  fi
  rm -f "$dst"
  rmdir "$UNIT_DIR/$u.d" 2>/dev/null || true
  say "removed $dst"
  changed=1
done

if [ "$changed" = 1 ] && [ -z "${BATON_UNIT_DIR:-}" ]; then
  systemctl daemon-reload
  say "systemctl daemon-reload done"
fi
