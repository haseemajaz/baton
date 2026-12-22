---
name: standards-go
description: Use when choosing a language for new code, deciding whether to rewrite a project, or writing, changing or reviewing Go code; holds the language policy, the approved Go stack and Go rules.
---

# Language policy and Go standards

## Language policy

| Use | Language |
|---|---|
| New backends, web apps, APIs, services, workers, integrations, CLI tools, MCP servers | Go |
| Windows endpoint/server scripts, AD, IIS, Intune/MDM scripts | PowerShell 7 (5.1 only where the target lacks 7) |
| macOS endpoint scripts and pkg postinstall | zsh |
| Native macOS / iOS | Swift |
| Android | Kotlin |
| Complex web frontends | TypeScript (strict) + React + Vite |
| Simple web UIs | Go `html/template` + HTMX |
| Windows/IIS-bound enterprise apps where Go is a poor fit | .NET, justified in an ADR |

Python only for: maintaining existing Python projects (skill `standards-python`); AI/ML, GPU workloads and data science; one-off analysis and reports not deployed as services; a vendor SDK that exists only in Python (state it in the README).

Rewrite an existing project in Go only when at least one holds, with the gain stated in an ADR:
- shipping a Python runtime or venv to the target is a burden (endpoints, servers without Python, signed single-binary distribution);
- a measured performance, memory or concurrency problem exists;
- the project is being redesigned anyway;
- it is small (about under 3k lines), actively maintained, and its deployment hurts.

Never rewrite a large, stable, well-tested project for language preference alone. A rewrite keeps behaviour, data and external contracts, and ships only after old and new are compared on real read-only data.

## Approved Go stack (deviations need a reason)
- Current stable Go, pinned with the `toolchain` line in `go.mod`; `CGO_ENABLED=0`.
- HTTP: `net/http` with Go 1.22+ `ServeMux` patterns; no web framework without justification.
- Logging: `log/slog`, JSON handler in production.
- Config: typed struct from env vars (+ optional file), validated at startup.
- SQLite `modernc.org/sqlite`; PostgreSQL `github.com/jackc/pgx/v5`; SQL Server `github.com/microsoft/go-mssqldb` (Windows integrated auth).
- Data access: `database/sql`/pgx with hand-written SQL or `sqlc`. No ORM.
- Migrations: `github.com/pressly/goose/v3`, embedded with `embed`.
- OpenAPI: spec-first `api/openapi.yaml` + `oapi-codegen` strict server.
- MCP servers: `github.com/modelcontextprotocol/go-sdk`.
- Windows service: `golang.org/x/sys/windows/svc`.
- Local secrets for CLIs and MCP servers: `github.com/zalando/go-keyring`.
- Tests: `testing` + `net/http/httptest`; avoid assertion/mocking frameworks unless they clearly help.
- Quality: `gofmt`, `go vet`, `golangci-lint`, `govulncheck`, `go test -race` where supported.
- Build: `go build -trimpath -ldflags "-s -w -X main.version=<git describe>"`.
- Static assets (Swagger UI, HTMX, CSS) embedded with `embed`, never from a CDN.

## Go rules
- Idiomatic code; `internal/` for encapsulation; small consumer-defined interfaces only at real boundaries.
- Errors explicit with context (`fmt.Errorf("...: %w", err)`), never ignored.
- `context.Context` and timeouts on every network and DB call.
- Bounded, owned goroutines, no leaks; graceful shutdown on SIGINT/SIGTERM (and service stop on Windows).
- `main.go` only wires dependencies and runs the lifecycle.

Layout: `cmd/<app>/main.go`, `internal/app`, `internal/config`, `internal/modules/<capability>/`, `internal/platform/` (database, logging, httpserver), `api/openapi.yaml`, `migrations/`, `web/`, `deployments/<target>/`, `docs/`, `tests/integration/`. Drop what the project does not need.
