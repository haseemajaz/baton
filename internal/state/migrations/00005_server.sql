-- +goose Up
-- Stage 3 (server role): login, connectors, satellite sync, project homes.
-- Timestamps are Unix seconds. Secrets never live here, only hashes.
CREATE TABLE auth_passkeys (
  id TEXT PRIMARY KEY,
  name TEXT,
  credential TEXT,
  created INT,
  last_used INT
);
CREATE TABLE auth_recovery (
  hash TEXT PRIMARY KEY,
  used_at INT
);
CREATE TABLE auth_sessions (
  hash TEXT PRIMARY KEY,
  created INT,
  last_seen INT,
  expires INT,
  agent TEXT
);
CREATE TABLE auth_enroll (
  hash TEXT PRIMARY KEY,
  expires INT
);
CREATE TABLE auth_failures (
  ts INT
);
CREATE TABLE connectors (
  name TEXT PRIMARY KEY,
  kind TEXT,
  config TEXT,
  status TEXT,
  checked_at INT,
  detail TEXT
);
CREATE TABLE devices (
  id TEXT PRIMARY KEY,
  name TEXT,
  token_hash TEXT,
  created INT,
  last_seen INT,
  revoked INT
);
CREATE TABLE sat_seen (
  device TEXT,
  seq INT,
  PRIMARY KEY (device, seq)
);
CREATE TABLE sat_commands (
  id TEXT PRIMARY KEY,
  device TEXT,
  project_key TEXT,
  kind TEXT,
  payload TEXT,
  created INT,
  acked INT,
  result TEXT
);
CREATE TABLE sat_outbox (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  kind TEXT,
  payload TEXT,
  created INT
);
CREATE TABLE project_keys (
  key TEXT PRIMARY KEY,
  device TEXT,
  local_id TEXT,
  project_id TEXT
);
CREATE TABLE project_home (
  project_id TEXT PRIMARY KEY,
  home TEXT NOT NULL DEFAULT 'local',
  upload INT NOT NULL DEFAULT 0,
  forgejo_repo TEXT,
  sync_state TEXT,
  sync_detail TEXT,
  synced_at INT
);
CREATE TABLE remote_spend (
  device TEXT PRIMARY KEY,
  day TEXT,
  usd REAL,
  codex_runs INT,
  updated INT
);

-- +goose Down
DROP TABLE remote_spend;
DROP TABLE project_home;
DROP TABLE project_keys;
DROP TABLE sat_outbox;
DROP TABLE sat_commands;
DROP TABLE sat_seen;
DROP TABLE devices;
DROP TABLE connectors;
DROP TABLE auth_failures;
DROP TABLE auth_enroll;
DROP TABLE auth_sessions;
DROP TABLE auth_recovery;
DROP TABLE auth_passkeys;
