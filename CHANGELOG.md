# Changelog

All notable changes to this project are documented in this file. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses [Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added

- Notification channels besides Telegram: Discord, Slack, ntfy, Matrix and a generic JSON webhook, any number at once.

### Fixed

- The Mac installer waits for the old Baton to stop before it starts the new one, and says so when it cannot.
- Moving a project to the server pushes its main branch first, so Forgejo makes it the default branch.
- `make ui` stops with a clear message when `web/node_modules` is a symbolic link, instead of emptying the folder
  behind the link.

## [0.1.0] - 2026-12-22

First public release.

### Added

- Backlog: one `BACKLOG.md` per repository, from the CLI, the MCP server and the web UI; decisions only the owner
  answers.
- Quality gate: `baton check` (gitleaks, disabled-TLS detection, linters, tests) as a pre-commit hook and on demand;
  `baton audit` against the standards, including configurable git identity rules (`[[audit.identity]]`).
- Cost report in API-equivalent USD from Claude Code and Codex logs and the usage other engines report.
- Plan limits: Claude and Codex 5-hour and weekly windows; the dispatcher waits at 90 %.
- Dispatcher: unattended `@agent` items in git worktrees with a daily budget, per-size caps and timeouts, one retry of
  transient failures, and a review branch that merges only on the owner's click.
- Engines: Claude Code, Codex, Gemini CLI, Antigravity CLI (experimental) and OpenCode, plus Claude Code profiles for
  DeepSeek and OpenRouter; routing per size with ordered fallbacks; per-engine credential isolation.
- Brain: project notes in a Markdown vault, with a lock directory shared with other tools.
- Server and satellite roles: a Linux server behind Cloudflare Access with passkey login, agents isolated as a separate
  user through `baton runner`, a Mac satellite that syncs usage, sessions and backlog state, and work projects that
  send only day totals.
- Guided setup: Setup page, connector cards with write-only secret fields, Add device pairing.
- Weekly retro that proposes kit changes as decisions with a metric and a revert condition.
- Configuration for time zone (`[dispatch] time_zone`, default the host's own zone, else UTC), work profile (`work_profile_name`), owner handle
  (`owner_handle`), vault name and brain lock directory.
- Upgrading an installation that predates these settings is fail safe: a database written before `work_profile_name`
  existed refuses to start until the key is set in the file (nothing is guessed or renamed; the marker is sticky), a
  scan never turns a work project into a non-work one (`baton profile ... --yes` does, on purpose), projects outside the
  configured `[[roots]]` are kept as they are, and missing vault, lock folder, owner handle and git name rules are
  warned about at start, in `baton doctor` and, in the server role, as generic ops alerts. Any `#needs-*` tag keeps a
  task away from the autopilot, bulk merge, Telegram and the dispatcher. `bootstrap.sh` no longer sets a time zone unless asked.
- Autopilot: opt-in automatic merging per project after the gate and a separate review run, routines on a schedule, and
  Telegram with a stop command. A circuit breaker stops automatic starts when the platform fails.
- Ask: a chat that turns a request into tasks, with past conversations, search and a model per message.
- Owner comments on tasks, a live log of a running agent with credentials masked, searchable run history, and success
  rate, time and cost per project and engine.
- The web UI can be installed as an app.
- Release builds: `make release VERSION=vX.Y.Z` (and the tag-triggered release workflow) builds darwin and linux for
  arm64 and amd64 with the version from the tag, a CycloneDX SBOM per binary and `SHA256SUMS`.
- `THIRD_PARTY_NOTICES.md` (Go modules, npm production packages, embedded fonts) and `config.example.toml` (every
  configuration key with its default), both generated (`make notices`, `make example-config`) and checked in CI.
- CI: a denylist job (private list in a repository secret, redacted output, pushes to main only) that keeps personal names, hosts and paths out of the repository, the quickstart path
  on Ubuntu and macOS, `CODE_OF_CONDUCT.md`, issue and pull request templates and Renovate.
- `docs/screenshots`: screenshots of the mock UI (example data), regenerated with `npm run screenshots` in `web/`.

### Changed

- The routines view and its help text say "the dispatcher's time zone" instead of a fixed zone.
- Tests, mock data and docs use neutral example names only.
- Everything that keeps a work profile out of Telegram, the chat model, the daily digest, routine messages, the
  agents' brain tools, adoption and new project names now follows `work_profile_name` and the new `restricted_terms`;
  nothing is built in. Without `work_profile_name` every profile but `private` is treated as work.
- `[[git.name_rule]]` forces the commit name for matching repos; the `needs-<handle>` tag is `needs-owner`
  (the old handle's tag is still read).
- A changed `work_profile_name` is applied to the stored projects and pseudonyms once, at the next start.
