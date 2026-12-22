# Contributing

Everyone taking part follows the [Code of Conduct](CODE_OF_CONDUCT.md).

Issues and pull requests are welcome. For anything larger than a small fix, open an issue first so we can agree on the
approach.

Good places to start: issues labelled `good first issue`, a notification channel or an engine you use yourself
([docs/extending.md](docs/extending.md) says which files to touch), and the documentation. [ROADMAP.md](ROADMAP.md) lists
what is planned and what is out of scope.

You do not need an account with any model provider to work on Baton: the tests use fake engines, and `npm run dev:mock` in
`web/` shows the whole UI with invented data.

## Ground rules

- Small, scoped changes; no unrelated refactoring in the same pull request.
- Go 1.27 with `CGO_ENABLED=0`, standard library first. New dependencies (Go or npm) need a discussion first.
- `cmd/baton/main.go` only dispatches subcommands; logic lives in `internal/<capability>/`.
- Every package has table tests; a bug fix comes with a regression test. Never weaken a test to make it pass.
- Never bind anything but `127.0.0.1`, in every role.
- Every acting CLI command has a visible button where it belongs in the UI; destructive ones confirm with one plain
  sentence of what happens. New actions keep it that way.
- No secrets anywhere: not in code, tests, fixtures, docs or commit messages. The repository uses a gitleaks
  pre-commit check; do not bypass it.

## Before you open a pull request

```sh
make check                          # gofmt, go vet, golangci-lint, go test -race
make ui                             # build the UI into internal/web/dist
cd web && npm run lint && npm test  # eslint and Playwright
```

Two files are generated, and CI fails when they are stale: run `make example-config` after you change a configuration key
or its comment in `internal/config`, and `make notices` after a dependency change (Go or npm; needs the module cache and
`make ui`). Dependency updates arrive as grouped Renovate pull requests (`renovate.json`); the same two commands apply.
A change must not bring in a personal name, host or path: the maintainers scan `main` against a private list of terms (CI
reports only a place and a short id), and tests and docs use example names and `example.com` addresses.

If you change `deploy/`, also run `bash deploy/deploy_test.sh` and `shellcheck` on the scripts. CI runs the same checks.

## License

Baton is licensed under the Apache License 2.0. By submitting a contribution you agree that it is licensed under the
same license (inbound = outbound, Apache-2.0 section 5); no separate CLA or sign-off is required.
