# Baton workflow

Routing: the main session plans and judges. Reading over 2 files: `explorer`; reviewing a diff: `reviewer` (`reviewer-deep` for size:l, #security, #data, #prod); size:s change: `implementer-small`. Not `general-purpose`/`Explore`. Codex: `explorer`, `baton-reviewer(-deep)`, lazycodex workers.

In a repository with `BACKLOG.md`:

1. Start by reading the backlog: `backlog_list` (`project_info` for type, brain note, gate) or `BACKLOG.md`; skill `backlog` has the format.
2. Work on a named item; non-trivial work gets one first (`backlog_add`, `backlog_update`). One item per session: when done or past ~150k context, write a handoff (state, next step, files) into the item and start fresh (`/clear`, new Codex thread).
3. What needs the owner's judgment becomes a decision (`decision_propose`) with options and a recommendation; continue meanwhile. Agents never answer decisions.
4. First format changed files (`gofmt -w`, `shellcheck`) and test touched packages; a behaviour change ships with a test that failed before. Then `check_run` must pass (skill `verify`); Done needs an Evidence note.
5. Every item has a size (`size:s|m|l`); it picks the model. `cost_summary` shows spend.

Standards: skill `standards-core`, the language skill and `standards-<profile>` if one exists (`project_info` shows it).

Without the MCP server: `baton list`, `baton add`, `baton move`, `baton check`.
