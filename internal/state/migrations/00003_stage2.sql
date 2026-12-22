-- +goose Up
-- Stage 2: live agent sessions, brain use, dispatched runs, worktrees, settings.

CREATE TABLE agent_sessions (
    tool TEXT NOT NULL,                 -- claude | codex
    session TEXT NOT NULL,
    project_id TEXT NOT NULL DEFAULT '',
    item_id TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL,                -- working | waiting | approval | ended (idle is derived)
    state_since INTEGER NOT NULL,
    last_action TEXT NOT NULL DEFAULT '',
    last_seen INTEGER NOT NULL,
    origin TEXT NOT NULL DEFAULT 'martin', -- martin | dispatch:<run id>
    cwd TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (tool, session)
);
CREATE INDEX agent_sessions_seen ON agent_sessions (last_seen);

CREATE TABLE brain_events (
    id INTEGER PRIMARY KEY,
    ts INTEGER NOT NULL,
    tool TEXT NOT NULL DEFAULT '',      -- claude | codex | baton
    session TEXT NOT NULL DEFAULT '',
    project_id TEXT NOT NULL DEFAULT '',
    op TEXT NOT NULL,                   -- context | search | read | write | log | review
    target TEXT NOT NULL DEFAULT '',    -- vault-relative note path or search scope; never content
    origin TEXT NOT NULL DEFAULT 'session' -- session | baton
);
CREATE INDEX brain_events_ts ON brain_events (ts);

CREATE TABLE runs (
    id TEXT PRIMARY KEY,                -- r-<unix>-<rand>
    project_id TEXT NOT NULL,
    item_id TEXT NOT NULL,
    tool TEXT NOT NULL,
    model TEXT NOT NULL,
    size TEXT NOT NULL,
    branch TEXT NOT NULL,
    base_branch TEXT NOT NULL,
    worktree TEXT NOT NULL,
    session TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL,                -- running | review | failed | merged | discarded | sent_back
    started INTEGER NOT NULL,
    ended INTEGER NOT NULL DEFAULT 0,
    usd REAL NOT NULL DEFAULT 0,
    cap_usd REAL NOT NULL DEFAULT 0,
    pid INTEGER NOT NULL DEFAULT 0,
    reason TEXT NOT NULL DEFAULT '',
    summary TEXT NOT NULL DEFAULT '',
    gates TEXT NOT NULL DEFAULT ''      -- formatted gate output
);
CREATE INDEX runs_state ON runs (state);
CREATE INDEX runs_item ON runs (project_id, item_id);

CREATE TABLE worktrees (
    path TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    item_id TEXT NOT NULL,
    run_id TEXT NOT NULL
);

CREATE TABLE settings (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- +goose Down
DROP TABLE settings;
DROP TABLE worktrees;
DROP TABLE runs;
DROP TABLE brain_events;
DROP TABLE agent_sessions;
