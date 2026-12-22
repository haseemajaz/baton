---
name: verify
description: Use before claiming any work is done, fixed or passing, and before moving a backlog item to Done or In review.
---

# Verify

1. Run the gates: MCP `check_run` (`full: true` before Done), or `baton check` in the repo. Pre-commit runs the fast set, `baton check --staged`.
2. Read the output. A failing check means not done: fix and rerun. Do not edit checks, baselines or lint config to get green; if a check is wrong, propose a `D-` item.
3. A missing tool is reported and skipped by baton, not a pass. Say which checks were skipped.
4. Also run what the gates cannot see: the changed behaviour itself (the command, endpoint or UI path, with real or copied data), and the project's own `make check` when it covers more than baton.
5. Record evidence on the item: `Evidence: <what ran> <result>, commit <sha or "uncommitted">`. Example: `Evidence: baton check green (gofmt, vet, lint, test -race), manual run of export on a copy of prod.db, uncommitted`.
6. Report to the owner with the same facts: what ran, what passed, what failed or was skipped, what remains.

Never write "should work", "tests pass" or "done" without output from this session that shows it. Verification by script is cheaper than re-reading files; prefer `check_run` over reading code again to convince yourself.

Do not bypass the pre-commit hook (`--no-verify`). If a blocking check (secrets, TLS verification) fires, fix the cause; a false positive becomes a `D-` item.
