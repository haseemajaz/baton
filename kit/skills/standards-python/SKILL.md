---
name: standards-python
description: Use when writing, changing or reviewing code in an existing Python project (pyproject.toml, requirements.txt or *.py), to bring it to the maintenance baseline.
---

# Python maintenance baseline

New Python code is allowed only where the language policy in `standards-go` permits it. Until a project meets the rewrite criteria there, keep it in Python and bring it to this baseline, one step per change:

- `uv` with `pyproject.toml` + `uv.lock`; pinned Python version in `.python-version`.
- `ruff` for lint and format; `pyright` or `mypy` configured; a `pytest` suite; `make check` or an equivalent single entry point.
- Internal CAs through `truststore` (OS trust store), never by disabling verification.
- The core security, config, logging, testing and production rules apply unchanged.

Gates baton runs: `ruff`, `pytest -x -q` (fast set); `mypy` when configured and `pip-audit` (full set). An unpinned `requirements.txt` is a backlog item (add `uv.lock`), not something to change silently inside unrelated work.

Secrets: `os.environ` -> `keyring.get_password(service, VAR)` -> `dotenv_values(".env")` -> fail naming the variable.
