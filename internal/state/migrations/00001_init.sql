-- +goose Up
CREATE TABLE projects (
    id TEXT PRIMARY KEY,
    path TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL,
    profile TEXT NOT NULL,
    track INTEGER NOT NULL DEFAULT 0,
    brain_note TEXT NOT NULL DEFAULT '',
    git INTEGER NOT NULL DEFAULT 0,
    remote INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE proposals (
    id INTEGER PRIMARY KEY,
    project_id TEXT NOT NULL,
    fp TEXT NOT NULL,
    kind TEXT NOT NULL,
    title TEXT NOT NULL,
    body TEXT NOT NULL DEFAULT '',
    priority INTEGER NOT NULL DEFAULT 0,
    tags TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'open',
    created_at INTEGER NOT NULL,
    UNIQUE (project_id, fp)
);
CREATE TABLE usage_files (
    path TEXT PRIMARY KEY,
    offset INTEGER NOT NULL DEFAULT 0,
    size INTEGER NOT NULL DEFAULT 0,
    mtime INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE usage (
    tool TEXT NOT NULL,
    session TEXT NOT NULL,
    msg_key TEXT NOT NULL,
    project_id TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    ts INTEGER NOT NULL,
    input INTEGER NOT NULL DEFAULT 0,
    output INTEGER NOT NULL DEFAULT 0,
    cache_write5m INTEGER NOT NULL DEFAULT 0,
    cache_write1h INTEGER NOT NULL DEFAULT 0,
    cache_read INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (tool, msg_key)
);
CREATE INDEX usage_ts ON usage (ts);
CREATE INDEX usage_session ON usage (tool, session);
CREATE TABLE sessions (
    tool TEXT NOT NULL,
    session TEXT NOT NULL,
    project_id TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    started INTEGER NOT NULL,
    ended INTEGER NOT NULL,
    cwd TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (tool, session)
);
CREATE TABLE events (
    id INTEGER PRIMARY KEY,
    ts INTEGER NOT NULL,
    kind TEXT NOT NULL,
    project_id TEXT NOT NULL DEFAULT '',
    text TEXT NOT NULL
);
CREATE INDEX events_ts ON events (ts);
CREATE TABLE gate_runs (
    id INTEGER PRIMARY KEY,
    ts INTEGER NOT NULL,
    project_id TEXT NOT NULL,
    mode TEXT NOT NULL,
    check_name TEXT NOT NULL,
    ok INTEGER NOT NULL,
    blocking INTEGER NOT NULL,
    skipped INTEGER NOT NULL
);
CREATE INDEX gate_runs_ts ON gate_runs (ts);
CREATE TABLE gate_policy (
    project_id TEXT NOT NULL,
    check_name TEXT NOT NULL,
    blocking INTEGER NOT NULL,
    PRIMARY KEY (project_id, check_name)
);
CREATE TABLE applies (
    id INTEGER PRIMARY KEY,
    item_ref TEXT NOT NULL,
    kind TEXT NOT NULL,
    target TEXT NOT NULL,
    backup_path TEXT NOT NULL DEFAULT '',
    post_hash TEXT NOT NULL DEFAULT '',
    commit_sha TEXT NOT NULL DEFAULT '',
    metric TEXT NOT NULL DEFAULT '',
    baseline REAL NOT NULL DEFAULT 0,
    applied_at INTEGER NOT NULL,
    reviewed_at INTEGER NOT NULL DEFAULT 0,
    reverted_at INTEGER NOT NULL DEFAULT 0
);

-- +goose Down
DROP TABLE applies;
DROP TABLE gate_policy;
DROP TABLE gate_runs;
DROP TABLE events;
DROP TABLE sessions;
DROP TABLE usage;
DROP TABLE usage_files;
DROP TABLE proposals;
DROP TABLE projects;
