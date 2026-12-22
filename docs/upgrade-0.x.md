# Upgrading an installation that ran before the settings became configurable

Earlier builds had the owner's work profile name, folders, vault, time zone and git identities built in. They are
settings now, with neutral defaults. An installation whose `config.toml` never named them keeps working, but on the
neutral defaults, so add the lines below. This page lists the lines for the installation it was written for (a Mac
satellite and its server); the values are examples: use your own.

**Apply these lines BEFORE installing this version. Baton refuses to start on an old database without them:** a database
written before `work_profile_name` existed makes `baton serve` and every acting command stop with an error that names this
page, until `work_profile_name` is set in the config file. `baton doctor` still runs. Nothing is applied for you, and nothing
is guessed, inferred or renamed when a key is missing:

- **Work profile.** Setting `work_profile_name` to the name already stored (for example `acme`) changes nothing; the first start
  after that writes a marker, and a later config that drops the key is refused again. Setting a different name rewrites the
  stored profiles and pseudonyms once.
- **Roots.** `[[roots]]` replaces the built-in root (`~/code`). A tracked project whose folder is under no configured root is
  kept as it is (never untracked, never withdrawn from the server, pseudonym kept) but a scan no longer refreshes it. A scan
  also never turns a work project into a non-work one if a root carries another profile; `baton profile <project> <profile>
  --yes` is the deliberate way. The start, `baton doctor` and the server's ops alert say so.
- **Time zone.** An unset `[dispatch] time_zone` follows the host's own zone (`TZ`, then `/etc/localtime`), UTC only when
  that cannot be told. `deploy/bootstrap.sh` no longer sets a zone unless you pass `--timezone`/`BATON_TIMEZONE`; the VM keeps
  its system zone. Setting it explicitly below makes that visible.
- **Git identity.** Without `[[git.name_rule]]`, Baton's own commits use the repo's `user.name`/`user.email`, else `[git]`
  `name`/`email` (no team name is built in); the start warns when recent commits were authored under another
  name. Without `[[audit.identity]]` the audit checks no identity (`baton doctor` says "none configured").
- **Other warnings** at start and in `baton doctor`: the vault folder is missing (server and satellite), an older shared lock
  folder under `~/.cache` exists while `brain_lock_dir` is unset, backlogs carry owners other than `@agent` while
  `owner_handle` is unset, `baton_repo` is unset and the default is not a folder. Any `#needs-*` tag (for example `#needs-alex` from an older backlog) is treated as "needs the
  owner" whatever `owner_handle` is: the autopilot, the review queue, Telegram /run and the dispatcher all leave it for a person (the owner's own Run button still starts it).
- What reaches Telegram or the health strip is generic ("run baton doctor"); details stay in the log and in `baton doctor`.

Top-level keys must stay above the first `[table]` of the file.

## The Mac (satellite)

`~/.config/baton/config.toml` today has `role = "satellite"` and a `[satellite]` table. Add, above `[satellite]`:

```toml
work_profile_name = "acme"
restricted_terms = ["acme"]
owner_handle = "alex"
vault_path = "~/Notes/Vault"
vault_name = "Vault"
brain_lock_dir = "~/.cache/notes-locks"
baton_repo = "~/code/baton"
excludes = ["scratch", "old-backups"]   # added to the built-in excludes

[[roots]]
path = "~/code/work"
profile = "acme"

[[roots]]
path = "~/code/private"
profile = "private"

[dispatch]
time_zone = "Europe/Berlin"

[[audit.identity]]
profile = "acme"
email = "dev@acme.example.com"

[[audit.identity]]
profile = "private"
not_email = "dev@acme.example.com"

[[audit.identity]]
profile = "private"
path_contains = "/labs"
name = "Labs Team"

[[git.name_rule]]
match = "labs"
name = "Labs Team"

[[git.name_rule]]
match = "labs_2026"
name = "Labs Team"
```

`[[git.name_rule]]` may sit beside a `[git]` table that holds the other `[git]` keys.

## The VM (server)

The file comes from `deploy/config.toml.tmpl` and sets the roots (`/srv/baton/repos`, profile `private`), `vault_path`,
`baton_repo`, `[server]` and `[git]`. Add, above the first table:

```toml
work_profile_name = "acme"
restricted_terms = ["acme"]
owner_handle = "alex"
vault_name = "Vault"
brain_lock_dir = "~/.cache/notes-locks"
```

and these tables anywhere after them:

```toml
[dispatch]
time_zone = "Europe/Berlin"

[[audit.identity]]
profile = "private"
not_email = "dev@acme.example.com"

[[audit.identity]]
profile = "private"
path_contains = "/labs@"
name = "Labs Team"

[[git.name_rule]]
match = "labs"
name = "Labs Team"

[[git.name_rule]]
match = "labs_2026"
name = "Labs Team"
```

The server does not need the `~/code/work` roots: Mac projects reach it as state from the satellite, not as folders.
`work_profile_name` must be the same on the server and the satellite.

## Checks after editing

1. `baton doctor`: the `upgrade: names and roots` line is `ok`, and `git identity rules` counts your rules.
2. Start Baton: no `work_profile_name is not set` and no `tracked project(s) are outside the configured [[roots]]` warning,
   and no such ops alert on the server (a fixed condition clears its alert at the next start).
3. Nothing was renamed: `work_profile_name = "acme"` equals the stored name, so the start changes no stored data.
