## What and why

<!-- One or two sentences. Link the issue if there is one. -->

## Checklist

- [ ] `make check` passes (gofmt, go vet, golangci-lint, `go test -race`)
- [ ] A bug fix has a regression test; a new package has table tests
- [ ] UI changes: `cd web && npm run lint && npm test` pass; a new acting CLI command has its button
- [ ] `deploy/` changes: `bash deploy/deploy_test.sh` and `shellcheck` pass
- [ ] Docs updated (README, `docs/`, `config.example.toml` via `make example-config`); no planned behaviour described as done
- [ ] No secrets, personal names, hosts or paths in code, tests, fixtures or docs (examples use `example.com`)
- [ ] `CHANGELOG.md` has a line under Unreleased for a user-visible change
