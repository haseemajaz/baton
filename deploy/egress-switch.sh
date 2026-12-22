#!/usr/bin/env bash
# Emergency switch for the agents' network restriction (T-56). Run as root on the VM.
#
#   egress-switch.sh off   restore the former, wider rule of baton-runner.service: agents may connect to
#                          any address but private networks, the tailnet and link-local (cloud metadata).
#                          Use it when the allowlisting proxy or an allowlist entry blocks work and the fix
#                          has to wait. Also set [egress] enabled = false in /srv/baton/.config/baton/config.toml
#                          (Baton then stops giving agents the proxy variables) and restart baton.
#   egress-switch.sh on    remove the drop-in: back to IPAddressDeny=any (loopback and the proxy only).
#   egress-switch.sh status
#
# It writes one drop-in, /etc/systemd/system/baton-runner.service.d/egress-off.conf, runs
# daemon-reload and restarts baton-runner (which kills the agents that are running: drain first,
# `baton drain on`, wait for `baton drain status` to say running=0). Nothing else changes.
set -euo pipefail

DROPIN_DIR="${EGRESS_DROPIN_DIR:-/etc/systemd/system/baton-runner.service.d}"
DROPIN="$DROPIN_DIR/egress-off.conf"
DENY="100.64.0.0/10 fd7a:115c:a1e0::/48 169.254.0.0/16 fe80::/10 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 fc00::/7"
DRY="${EGRESS_DRY:-0}"

do_() { if [ "$DRY" = 1 ]; then printf 'would:'; printf ' %q' "$@"; printf '\n'; else "$@"; fi; }
usage() { echo "usage: $0 off|on|status" >&2; exit 2; }
[ $# -eq 1 ] || usage

case "$1" in
  off)
    do_ mkdir -p "$DROPIN_DIR"
    if [ "$DRY" = 1 ]; then
      echo "would write $DROPIN: IPAddressDeny= then IPAddressDeny=$DENY"
    else
      # An empty assignment resets the list; the next line sets the former one (allow localhost stays).
      printf '[Service]\n# Written by deploy/egress-switch.sh off. Remove it (egress-switch.sh on) to restore the allowlist.\nIPAddressDeny=\nIPAddressDeny=%s\n' "$DENY" >"$DROPIN.tmp"
      chmod 0644 "$DROPIN.tmp"
      mv -f "$DROPIN.tmp" "$DROPIN"
    fi
    do_ systemctl daemon-reload
    do_ systemctl restart baton-runner
    echo "egress restriction OFF for agents (former deny list). Set [egress] enabled = false in the Baton config and restart baton."
    ;;
  on)
    do_ rm -f "$DROPIN"
    do_ systemctl daemon-reload
    do_ systemctl restart baton-runner
    echo "egress restriction ON for agents (loopback and the proxy only). Remove [egress] enabled = false from the Baton config and restart baton."
    ;;
  status)
    if [ -e "$DROPIN" ]; then echo "egress restriction: OFF ($DROPIN exists)"; else echo "egress restriction: ON (no drop-in)"; fi
    ;;
  *) usage ;;
esac
