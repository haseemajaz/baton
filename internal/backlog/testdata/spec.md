# Backlog

## Needs decision
- [ ] D-4 Move billing_sync service-account password out of the pkg build scripts p1 #security
  Context: password is hardcoded in 2 scripts; repo held without a commit because of it.
  Options: (a) macOS Keychain via go-keyring at build time; (b) MDM secure variable at install time.
  Recommendation: (b), nothing secret ever lands on the build Mac.

## Ready
- [ ] T-12 Add uv.lock to acme_api backend p2 #deps @agent size:s

## In progress
- [ ] T-9 Pin LDAPS CA in auth_gateway p1 #security @owner

## In review
- [ ] T-11 Add golangci-lint config p3 #quality @agent  Branch: baton/T-11

## Blocked
- [ ] T-7 Inventory app nightly backup p2 #ops  Blocked: needs db_backupoperator grant (DBA)

## Done
- [x] D-2 Use Go for log_viewer rewrite? Decision: no, keep Python (2026-12-18)
- [x] T-5 Add golangci-lint config p3 #quality  Evidence: `baton check` green, commit abc123
