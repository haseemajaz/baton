---
name: backlog
description: Use when a repository has BACKLOG.md and you need to read, add, move or finish a backlog item, or propose a decision.
---

# Backlog

Change the backlog through the baton MCP tools or CLI; they lock the file and refuse conflicting edits. Edit `BACKLOG.md` by hand only when neither works, touching only your item's lines.

Before non-trivial work, read the project's brain note (`project_info` names it; else `brain_search`).

## Format

```
# Backlog

## Needs decision
- [ ] D-4 Move the service password out of build scripts p1 #security
  Context: hardcoded in 2 scripts.
  Options: (a) Keychain at build time; (b) MDM variable at install time.
  Recommendation: (b), no secret on the build Mac.

## Ready
- [ ] T-12 Add uv.lock p2 #deps @agent size:s

## In progress

## In review
- [ ] T-11 Lint config p3 @agent  Branch: baton/T-11

## Blocked
- [ ] T-7 Nightly backup p2 #ops  Blocked: needs db_backupoperator grant

## Done
- [x] D-2 Use Go for the rewrite? Decision: no, keep Python (2026-12-18)
- [x] T-5 Pin deps p3  Evidence: `baton check` green, commit abc123
```

- Sections are statuses, in this fixed order.
- Item line: `- [ ]` (`- [x]` in Done), ID, title, then optional tokens: `p1|p2|p3`, `#tag` (repeatable), `@agent` or `@<person>`, `size:s|m|l`, `fp:<hex>` (audit fingerprint, baton only).
- IDs: `D-n` decision, `T-n` task or bug, per repo, never reused. Next = highest in `BACKLOG.md` or `docs/backlog-archive.md` plus one.
- Notes: `Key: text` with key `Evidence`, `Decision`, `Blocked`, `Branch`, `Diff`, `Context`, `Options` or `Recommendation`; inline after two spaces at the line end, or on body lines indented two spaces.
- Body lines starting `>> ` are the owner's comments: follow them, never write or change one.
- A `D-` item always has Context, Options (lettered), Recommendation.
- Dependencies: a body line `After T-1 and T-2.` or `Depends: T-1, T-2` (same repo) holds the item until they are Done.
- Never reformat unknown lines or other items.

## Rules

- Add only work that outlives the session; never duplicate.
- Size: `s` one small change, `m` a few files with tests, `l` cross-module or risky. `@agent`: s, m on Sonnet; l, #security, #data, #prod, #arch, #design on Opus.
- Done needs an Evidence note; Blocked needs a Blocked note naming what unblocks it.
- Agents propose decisions and keep working; they never answer, close or move a `D-` item. The owner answers in the baton UI or with `baton decide`.
- Commit `BACKLOG.md` with the work it describes.
