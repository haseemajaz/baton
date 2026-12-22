-- +goose Up
-- Routines (T-45): scheduled agent jobs and the built-in daily digest. schedule is the JSON of
-- routines.Schedule; next_run is the unix time of the next firing (0 = none, e.g. paused). A run of
-- a routine that uses an agent also has a row in runs (item id R-<routine id>), linked by run_id.
CREATE TABLE routines (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  builtin TEXT NOT NULL DEFAULT '' CHECK (builtin IN ('', 'digest')),
  kind TEXT NOT NULL CHECK (kind IN ('report', 'plan', 'digest')),
  project_id TEXT NOT NULL DEFAULT '',
  schedule TEXT NOT NULL,
  size TEXT NOT NULL DEFAULT 'm',
  model TEXT NOT NULL DEFAULT '',
  instructions TEXT NOT NULL DEFAULT '',
  ready_target INTEGER NOT NULL DEFAULT 0,
  max_new INTEGER NOT NULL DEFAULT 0,
  autostart INTEGER NOT NULL DEFAULT 0,
  max_size TEXT NOT NULL DEFAULT 'm',
  cap_run_usd REAL NOT NULL DEFAULT 0,
  cap_day_usd REAL NOT NULL DEFAULT 0,
  paused INTEGER NOT NULL DEFAULT 0,
  next_run INTEGER NOT NULL DEFAULT 0,
  created INTEGER NOT NULL,
  updated INTEGER NOT NULL,
  created_by TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX routines_builtin ON routines (builtin) WHERE builtin != '';

CREATE TABLE routine_runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  routine_id INTEGER NOT NULL REFERENCES routines (id) ON DELETE CASCADE,
  state TEXT NOT NULL CHECK (state IN ('running', 'done', 'failed', 'skipped')),
  origin TEXT NOT NULL CHECK (origin IN ('schedule', 'missed', 'manual')),
  started INTEGER NOT NULL,
  ended INTEGER NOT NULL DEFAULT 0,
  run_id TEXT NOT NULL DEFAULT '',
  usd REAL NOT NULL DEFAULT 0,
  reason TEXT NOT NULL DEFAULT '',
  result TEXT NOT NULL DEFAULT '',
  filed TEXT NOT NULL DEFAULT ''
);
CREATE INDEX routine_runs_routine ON routine_runs (routine_id, id);
CREATE INDEX routine_runs_started ON routine_runs (started);

-- +goose Down
DROP TABLE routine_runs;
DROP TABLE routines;
