#!/usr/bin/env bash
# Keeps the backup private key (age identity) in Vaultwarden, through the Bitwarden CLI (bw), on the Mac.
# The VM holds only the public key (credential backup-age-recipient); the private key never lives there.
#
# Usage: backup-key.sh store [--file FILE] [--replace]  put the key file into Vaultwarden; an item that holds
#                                                       another key is refused unless --replace (confirmed;
#                                                       the old item is kept, renamed)
#        backup-key.sh check [--file FILE]   compare the public key of the Vaultwarden copy, the key file
#                                            (if present) and the VM's backup-age-recipient
#        backup-key.sh fetch                 print the key from Vaultwarden on stdout (for a pipe, never a tty)
#        backup-key.sh to-vm [HOST]          copy the key from Vaultwarden to HOST:~/baton-backup.key (0600)
#                                            over ssh stdin, for a restore or a drill; remove it afterwards
#
# bw asks for the master password itself when the vault is locked; this script never sees it. The key passes
# only through pipes and a 0700 temp dir, never argv. The vault session is given to bw alone, never exported to
# other programs, and the vault is locked again on exit when this script unlocked it. Item: "Baton backup key
# (age)", a secure note in the personal vault (not an organisation); the key in the notes, the public key in the
# field "recipient". Environment: BATON_BACKUP_KEY (default ~/baton-backup.key), BATON_VM (default baton-vm).
set -euo pipefail

ITEM_NAME="Baton backup key (age)"
KEY_FILE="${BATON_BACKUP_KEY:-$HOME/baton-backup.key}"
VM="${BATON_VM:-baton-vm}"
TTY="${BATON_TTY:-/dev/tty}" # tests point this at a file

die() { echo "backup-key: $*" >&2; exit 1; }
say() { echo "backup-key: $*" >&2; }
usage() { sed -n '5,12p' "$0" | sed 's/^# \{0,1\}//' >&2; exit 2; }

for tool in bw jq age-keygen ssh; do command -v "$tool" >/dev/null || die "$tool not found"; done

# The session lives in an unexported variable; only bw gets it.
SESSION="${BW_SESSION:-}"
unset BW_SESSION
bw() { BW_SESSION="$SESSION" command bw "$@"; }

CMD="${1:-}"; [ -n "$CMD" ] || usage; shift
REPLACE=0
case "$CMD" in
  store|check)
    while [ $# -gt 0 ]; do
      case "$1" in
        --file) [ $# -ge 2 ] || usage; KEY_FILE="$2"; shift ;;
        --replace) [ "$CMD" = store ] || usage; REPLACE=1 ;;
        *) usage ;;
      esac
      shift
    done ;;
  fetch) [ $# -eq 0 ] || usage ;;
  to-vm) [ $# -le 1 ] || usage; VM="${1:-$VM}" ;;
  *) usage ;;
esac
case "$VM" in -*|'') die "bad host: $VM" ;; esac

TMP="$(mktemp -d)"; chmod 700 "$TMP"
WE_UNLOCKED=0
cleanup() {
  rm -rf "$TMP"
  if [ "$WE_UNLOCKED" = 1 ]; then bw lock >/dev/null 2>&1 || true; fi
}
trap cleanup EXIT

unlock() {
  local status
  status="$(bw status | jq -r .status)" || die "bw status failed"
  case "$status" in
    unauthenticated) die "bw is not logged in: run 'bw login' first" ;;
    unlocked) [ -n "$SESSION" ] || die "bw reports unlocked without a session" ;;
    locked)
      say "unlock Vaultwarden ($(bw config server)); bw asks for the master password"
      # bw prompts on the terminal (stderr); without one it cannot ask, and the unlock fails.
      SESSION="$(command bw unlock --raw <"$TTY")" || die "unlock failed (run it in a terminal)"
      [ -n "$SESSION" ] || die "unlock gave no session"
      WE_UNLOCKED=1 ;;
    *) die "unexpected bw status: $status" ;;
  esac
  bw sync >/dev/null || die "bw sync failed"
}

# find_item prints the id of the personal-vault item with exactly ITEM_NAME, nothing when there is none.
# A failed search is an error, never "no item" (that would store a second copy).
find_item() {
  local out ids n
  out="$(bw list items --search "$ITEM_NAME")" || die "bw list failed"
  ids="$(jq -r --arg n "$ITEM_NAME" '[.[] | select(.name == $n and .organizationId == null) | .id] | .[]' <<<"$out")" \
    || die "bw list gave unreadable output"
  n="$(printf '%s' "$ids" | grep -c . || true)"
  [ "$n" -le 1 ] || die "$n items named \"$ITEM_NAME\"; keep one"
  printf '%s' "$ids"
}

# item_key writes the key held by item $1 into file $2; dies when the item holds none.
item_key() {
  local item
  item="$(bw get item "$1")" || die "bw get item failed"
  [ "$(jq -r .type <<<"$item")" = 2 ] || die "item \"$ITEM_NAME\" is not a secure note; not touching it"
  ( umask 077; jq -r '(.notes // "") | rtrimstr("\n")' <<<"$item" >"$2" )
  grep -q '^AGE-SECRET-[K]EY-' "$2" || die "item \"$ITEM_NAME\" holds no age key"
}

vault_key() {
  local id
  id="$(find_item)" || exit 1
  [ -n "$id" ] || die "no item \"$ITEM_NAME\" in Vaultwarden; run: $0 store"
  item_key "$id" "$1"
}

pubkey() { age-keygen -y "$1"; }

vm_recipient() {
  ssh -n -o BatchMode=yes -o ConnectTimeout=10 -- "$VM" 'sudo -n cat /etc/baton/credentials/backup-age-recipient' \
    | tr -d '[:space:]'
}

confirm_replace() {
  local answer
  say "the item holds $1; replacing it with $2 makes backups encrypted to the old key unrestorable from Vaultwarden"
  printf 'backup-key: type "replace" to continue: ' >&2
  read -r answer <"$TTY" || die "no answer; nothing changed"
  [ "$answer" = replace ] || die "not confirmed; nothing changed"
}

case "$CMD" in
  store)
    [ -f "$KEY_FILE" ] || die "key file $KEY_FILE not found"
    PUB="$(pubkey "$KEY_FILE")" || die "$KEY_FILE is not an age identity"
    unlock
    ID="$(find_item)" || exit 1
    if [ -n "$ID" ]; then
      item_key "$ID" "$TMP/old" || exit 1
      OLD="$(pubkey "$TMP/old")" || die "the stored key is not an age identity"
      if [ "$OLD" = "$PUB" ]; then
        say "already stored: the Vaultwarden copy is this key ($PUB)"
        exit 0
      fi
      [ "$REPLACE" = 1 ] || die "the item holds another key ($OLD, not $PUB); nothing changed (--replace to overwrite)"
      confirm_replace "$OLD" "$PUB"
      # Nothing is deleted: the old item is renamed and kept, the new key goes into a new item.
      KEPT="$ITEM_NAME replaced $(date +%Y-%m-%d-%H%M%S)"
      bw get item "$ID" | jq --arg n "$KEPT" '.name = $n' | bw encode | bw edit item "$ID" >/dev/null \
        || die "renaming the old item failed; nothing changed"
      say "kept the old key as \"$KEPT\""
      ID=""
    fi
    SRC="$(bw get template item)" || die "bw get template failed"
    ( umask 077
      jq --arg name "$ITEM_NAME" --rawfile key "$KEY_FILE" --arg pub "$PUB" '
          .type = 2 | .secureNote = {type: 0} | .name = $name | .notes = $key
          | .login = null | .card = null | .identity = null | .sshKey = null
          | .fields = ([(.fields // [])[] | select(.name != "recipient")]
                       + [{name: "recipient", value: $pub, type: 0}])' <<<"$SRC" >"$TMP/item.json" )
    bw encode <"$TMP/item.json" | bw create item >/dev/null || die "bw create failed"
    say "created item \"$ITEM_NAME\""
    bw sync >/dev/null || die "bw sync failed"
    vault_key "$TMP/key"
    [ "$(pubkey "$TMP/key")" = "$PUB" ] || die "read-back mismatch: the Vaultwarden copy is not the key file"
    say "verified: the Vaultwarden copy decrypts as $PUB"
    ;;
  check)
    unlock
    vault_key "$TMP/key"
    VPUB="$(pubkey "$TMP/key")"
    echo "vaultwarden: $VPUB"
    rc=0
    if [ -f "$KEY_FILE" ]; then
      FPUB="$(pubkey "$KEY_FILE")"; echo "key file:    $FPUB ($KEY_FILE)"
      [ "$FPUB" = "$VPUB" ] || { say "MISMATCH: key file and Vaultwarden differ"; rc=1; }
    else
      echo "key file:    none ($KEY_FILE)"
    fi
    if RPUB="$(vm_recipient)" && [ -n "$RPUB" ]; then
      echo "VM encrypts: $RPUB ($VM backup-age-recipient)"
      [ "$RPUB" = "$VPUB" ] || { say "MISMATCH: the VM encrypts backups to another key; they cannot be restored with this one"; rc=1; }
    else
      say "could not read the VM's backup-age-recipient over ssh $VM (see ssh's message above)"; rc=1
    fi
    [ "$rc" = 0 ] && say "ok: backups the VM writes can be restored with the key in Vaultwarden"
    exit "$rc"
    ;;
  fetch)
    [ ! -t 1 ] || die "refusing to print the private key to a terminal; pipe it"
    unlock
    vault_key "$TMP/key"
    cat "$TMP/key"
    ;;
  to-vm)
    unlock
    vault_key "$TMP/key"
    VPUB="$(pubkey "$TMP/key")"
    # On the VM: refuse an existing file, write a private temp file, move it in place, print its public key.
    # shellcheck disable=SC2016 # expanded on the VM
    GOT="$(ssh -o BatchMode=yes -- "$VM" 'set -eu; umask 077; f="$HOME/baton-backup.key"
      if [ -e "$f" ] || [ -L "$f" ]; then echo "$f exists; remove it first" >&2; exit 3; fi
      t="$(mktemp "$HOME/.baton-backup.key.XXXXXX")"; trap '"'"'rm -f "$t"'"'"' EXIT
      cat >"$t"; p="$(age-keygen -y "$t")"; mv "$t" "$f"; trap - EXIT; echo "$p"' <"$TMP/key")" \
      || die "copy to $VM failed; no key file was left there"
    [ "$GOT" = "$VPUB" ] || die "the copy on $VM does not match the Vaultwarden key; remove it: ssh $VM 'shred -u ~/baton-backup.key'"
    say "copied to $VM:~/baton-backup.key ($VPUB); remove it after the restore: ssh $VM 'shred -u ~/baton-backup.key'"
    ;;
esac
