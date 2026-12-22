#!/usr/bin/env bash
# Run on the Mac. Warns when part of the Obsidian vault is only an iCloud placeholder
# (".<name>.icloud"), because Syncthing then ships an empty stub to the VM.
# Fix: Finder > right-click the vault folder > Keep Downloaded.
# Usage: check-keep-downloaded.sh VAULT_DIR     (or set BATON_VAULT and give no argument)
set -euo pipefail

VAULT="${1:-${BATON_VAULT:-}}"
[ -n "$VAULT" ] || { echo "usage: $0 VAULT_DIR  (or set BATON_VAULT)" >&2; exit 2; }
[ -d "$VAULT" ] || { echo "error: $VAULT is not a directory" >&2; exit 2; }

n="$(find "$VAULT" -name '.*.icloud' -type f 2>/dev/null | wc -l | tr -d ' ')"
if [ "$n" -gt 0 ]; then
  echo "warning: $n file(s) in $VAULT are not downloaded from iCloud."
  echo "Finder > right-click the vault folder > Keep Downloaded, wait for the download, then run this again."
  exit 1
fi
echo "ok: no iCloud placeholders in $VAULT"
