---
name: review
description: Use when a change is ready for review, before moving an item to In review or Done, or when delegating exploration, review or a small implementation to a cheaper agent.
---

# Review

## Which agent

| Work | Claude Code | Codex |
|---|---|---|
| Search, reading, "where is X" | `explorer` | `explorer` |
| Review of a `size:s` or `size:m` diff | `reviewer` | `baton-reviewer` |
| Review of a `size:l` diff, or item tagged `#security`, `#data`, `#prod` | `reviewer-deep` | `baton-reviewer-deep` |
| Implementing a `size:s` item | `implementer-small` | `lazycodex-worker-low` |
| Implementing `size:m` / `size:l` | main session | `lazycodex-worker-medium` / `lazycodex-worker-high` |

An item without a size counts as `m`. Do not review your own diff in the main session when an agent can; that costs more and finds less.

## Brief

Give the reviewer: the item ID and title, the acceptance criteria, the base ref (`git diff <base>`), and the gate output from `verify`. Not your conclusions.

## Checklist (diff only)

Review the diff and only the code it touches. Pre-existing problems outside the diff are not findings; note them as a possible backlog item.

1. Correctness: does it do what the item asks; edge cases, error paths, off-by-one, nil/empty input, concurrency, time zones.
2. Tests: new behaviour and every bug fix have a test that fails without the change; no weakened or deleted assertions; no tests that only mirror constants.
3. Security: no secrets, no disabled TLS verification, input validated at the boundary, parameterised queries, no personal data in logs or fixtures, least privilege.
4. Data: migrations versioned and reversible or backed up, no destructive operation without dry-run or confirm, transactions where work must be atomic.
5. Scope: no unrelated refactoring, no dead code left, no new dependency or language without reason.
6. Operability: errors carry context, timeouts on network and DB calls, logs useful and without secrets.
7. Docs and contracts: OpenAPI, README, `.env.example`, AGENTS.md updated when behaviour or config changed.

## Output

Findings by severity (blocker, major, minor) with `file:line`, why it matters and the fix. Then a verdict: approve or request changes. Any blocker means request changes.

The main session fixes findings, reruns `verify`, and records the review on the item (`Evidence: ... reviewed by reviewer, 0 blockers`).
