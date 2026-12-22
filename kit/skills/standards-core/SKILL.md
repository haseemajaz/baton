---
name: standards-core
description: Use whenever writing, changing or reviewing code in any project; the engineering rules shared by every workspace (architecture, code, APIs, security, data, jobs, config, logging, tests, git, deployment, docs, done).
---

# Engineering standards: core

Applies to every project and every agent. Load the workspace skill (`standards-<profile>` for the project's root profile, when one exists) and the language skill with it. A project's `AGENTS.md` may add rules or record an approved exception; it never silently overrides these.

Work as a senior engineer on long-lived internal production systems: correct, secure, maintainable, easy to operate. Build for actual requirements, not imagined ones.

Priority when goals conflict: correctness > security and data integrity > maintainability > simplicity > reliability > performance > development speed.

## Architecture
- Default: modular monolith, one deployable binary, organised by business capability (handler, service, repository, model, tests per capability); infrastructure and config in their own packages.
- Business logic never depends on HTTP handlers, UI, database drivers or a vendor API.
- Modules talk through exported contracts, never another module's internals or tables. No cycles, no shared mutable globals.
- No microservices, message brokers, Kubernetes or extra infrastructure without a demonstrated need.
- Each external system lives behind one adapter package; adding a provider touches no unrelated module.
- Fit the layout to the project's size. No empty packages, no unused deployment targets.
- A new language, framework, database or infrastructure component needs a short ADR.

## Code
- Focused files and functions; names state business intent; readable over clever.
- No `utils`/`common`/`helpers` dumping grounds without a defined purpose.
- No magic numbers or environment-specific values in code (hosts, OUs, tenant IDs go to config).
- Reuse existing code; remove code the change makes obsolete.
- Comments explain why. Temporary hacks carry `TODO(reason, removal plan)`.
- No arbitrary length limits; split when responsibility, readability or testing justify it.

## APIs
- REST under `/api/v1/`, correct methods and status codes, one error body `{"error":{"code","message","details"}}`, validation at the boundary, pagination for lists, idempotency for retried writes, backward compatibility for existing clients.
- Long-running services expose `/healthz` (alive), `/readyz` (dependencies reachable) and `/version`.
- APIs used by other systems or people: OpenAPI in `api/openapi.yaml` (tags per module, auth, schemas, errors, constraints, examples), served at `/openapi.json` with Swagger UI at `/swagger/` (authenticated or disabled in production when needed), validated in CI. Internal endpoints used only by the app's own server-rendered UI need no Swagger.
- An API change is not done until the spec is updated and validated.

## Security
- No secrets in source, examples, docs, scripts, logs, argv, test fixtures or AI prompts. Ever. The workspace skill may point to longer rules and copy-ready loaders. In short:
  - every secret has an `UPPER_SNAKE` name listed in the committed `.env.example`;
  - code resolves it: environment variable -> OS secret store (macOS Keychain: service = project folder in kebab-case, account = variable name; Windows Credential Manager) -> gitignored `.env` (`0600` or strict ACL, parsed, never sourced) -> prompt (interactive CLIs only) -> fail naming the variable;
  - servers and scheduled tasks: environment variables or a `.env` owned by the service identity;
  - macOS pkg and scripts never embed passwords in build scripts: resolve at build time with the loader, deliver through MDM, or generate on the device;
  - every repo has a gitleaks pre-commit hook;
  - a secret that was ever committed or shared in a file is compromised: rotate it.
- TLS verification is never disabled (`InsecureSkipVerify`, `verify=False`, `rejectUnauthorized:false`, `-SkipCertificateCheck`, accept-all callbacks). Trust internal CAs through the OS store; pin the certificate or fingerprint of devices with self-signed certificates. A custom validator that still checks the chain is acceptable when documented.
- Local accounts hash passwords with argon2id.
- Least privilege for service accounts, DB users and API tokens; read-only where possible.
- Parameterised queries only; protect against XSS, CSRF, SSRF and path traversal; cookies `HttpOnly`, `Secure`, `SameSite`; no stack traces or internals in responses.
- Audit log for security-sensitive and destructive operations: who, what, when, target, result.
- Personal data: collect the minimum, restrict access, define retention; never in logs, test fixtures or AI prompts beyond what the task needs.
- Never weaken a security control to make something work. Exceptions need the owner's explicit approval and are recorded in the project's `AGENTS.md`.

## Data
- SQLite by default for single-instance tools: WAL, `foreign_keys=ON`, busy timeout, transactions, consistent backups (`VACUUM INTO` or backup API), local disk only.
- PostgreSQL when concurrency, several instances or existing infrastructure justify it. Support one engine unless the project truly needs more.
- Version-controlled migrations only; never change a production schema by hand; preserve data on upgrade.
- Constraints, indexes, transactions for atomic work, no N+1 queries, paginate large reads.

## Integrations and jobs
- Explicit request/response models, validated responses, connect and request timeouts, bounded retries with backoff only for idempotent calls, respect rate limits, refresh tokens.
- Never log tokens or payloads containing personal data.
- Tools or jobs that change external systems (wipe, delete, retire, reassign) have a preview + confirm flow or a dry-run mode, and write an audit entry.
- Jobs tolerate restarts, prevent duplicate runs (lock or lease), are idempotent, record status, duration, errors and retries; with an admin UI they expose last/next run, history, manual trigger, enable/disable.
- No loop without cancellation and delay; no unlimited retries.

## Configuration
- Typed, validated at startup with clear errors, secure defaults. `.env.example` (or `config.example.*`) lists every option with placeholders and stays current.
- Operations platforms make routine settings editable in the admin UI, audited, and say which need a restart.

## Logging
- Structured logs, consistent levels, request/correlation ID, no secrets or personal data.
- Distinguish own errors from dependency failures. Respect the host's log rotation.

## Tests
- Unit tests for business logic, validation, error paths and edge cases; deterministic.
- Integration tests against real SQLite/Postgres (not mocks), HTTP handlers, auth, migrations, adapter contracts (recorded or fake vendor responses).
- Every bug fix gets a regression test. Never weaken or delete tests to make a build pass.
- Production systems: read-only calls are allowed for development when no test environment exists; every write to production needs the owner's explicit approval per action, unless a standing approval is recorded in the project's `AGENTS.md` or brain note.
- Report executed, failed and skipped tests honestly. Never claim a check passed without running it.

## Repository and CI
- Every project is a git repository from the first commit, with a `.gitignore` excluding `.env`, venvs, `node_modules`, build output, databases and logs. No folder backup copies (`*-backups`, `*.baseline-*`, `_v2`): use branches and tags.
- Commit only when asked, on a branch; never push, merge or deploy without authorisation.
- Small scoped changes; no unrelated refactoring; never overwrite others' changes.
- One entry point for checks: `make check` (fmt, vet/lint, test, build, vulnerability scan, OpenAPI validation); Windows-only projects provide `build.ps1` with the same targets. CI, where it exists, runs the same checks on every push.
- Dependencies pinned with lockfiles, minimal third-party dependencies, updates via Dependabot/Renovate where CI exists.
- Versioned artifacts: git tag = version, embedded in the binary.
- Local dev servers never use or stop ports other services on the host already use (the workspace skill lists them).

## Deployment and production
- First establish the target: OS, web server, database, service manager, network, auth, monitoring, backup. Do not assume Linux, Docker or a web server.
- Prefer a native binary under the host's service manager, behind the existing web server as reverse proxy and TLS terminator; bind to loopback; configure trusted proxy headers.
- Create deployment artifacts only for targets in use; document install, upgrade and rollback.
- Production: no deploy, restart, schema change, destructive file or DB operation, or web-server reconfiguration without explicit authorisation. Before an approved upgrade back up binary, config and data; verify health after; keep a rollback path; prefer disabling to deleting.
- Monitoring: use what the target already runs; health endpoints check real output, not only liveness.

## Documentation
- `README.md`: purpose, stack, prerequisites, setup, config, build/test, usage.
- `AGENTS.md`: project rules, approved exceptions, gotchas for agents.
- `docs/deployment.md` for deployed apps; `docs/architecture.md` with more than one module; `docs/adr/NNNN-title.md` for significant decisions (language, database, infrastructure, breaking API).
- Short and true to the implementation; never describe planned behaviour as done.

## Workflow
- Before: understand the requirement; read existing code, conventions, tests and docs; find reusable code; check security, data and deployment impact; choose the simplest maintainable design.
- Ask only when a decision has significant architecture, security, cost, production, data or product impact (as a backlog decision when the repo has `BACKLOG.md`); otherwise use project conventions and sensible defaults.
- Done means: meets acceptance criteria; boundaries respected; tests added and passing; builds; lint and security checks run; OpenAPI updated if the API changed; migrations included; config and docs updated; no unexplained stubs; limitations reported.
- Final report, concise: Summary; Architecture (modules, decisions); Validation (what ran, results); Deployment (config, migrations, restarts); Remaining (limitations, risks, approvals needed).
