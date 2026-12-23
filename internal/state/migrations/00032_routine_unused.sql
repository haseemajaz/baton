-- +goose Up
-- The built-in weekly check of unused projects: the two CHECK lists of routines get 'unused'. SQLite
-- cannot change a CHECK, so both tables are copied, with their rows and ids.
CREATE TABLE routines_new (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  builtin TEXT NOT NULL DEFAULT '' CHECK (builtin IN ('', 'digest', 'unused')),
  kind TEXT NOT NULL CHECK (kind IN ('report', 'plan', 'digest', 'unused')),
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
INSERT INTO routines_new SELECT * FROM routines;
CREATE TABLE routine_runs_new (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  routine_id INTEGER NOT NULL REFERENCES routines_new (id) ON DELETE CASCADE,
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
INSERT INTO routine_runs_new SELECT * FROM routine_runs;
-- ids are never used again (a run's item is R-<routine id>), so the counters move too
UPDATE sqlite_sequence SET seq = (SELECT o.seq FROM sqlite_sequence o WHERE o.name = 'routines') WHERE name = 'routines_new';
UPDATE sqlite_sequence SET seq = (SELECT o.seq FROM sqlite_sequence o WHERE o.name = 'routine_runs') WHERE name = 'routine_runs_new';
-- the runs go first: dropping routines would delete them
DROP TABLE routine_runs;
DROP TABLE routines;
ALTER TABLE routines_new RENAME TO routines;
ALTER TABLE routine_runs_new RENAME TO routine_runs;
CREATE UNIQUE INDEX routines_builtin ON routines (builtin) WHERE builtin != '';
CREATE INDEX routine_runs_routine ON routine_runs (routine_id, id);
CREATE INDEX routine_runs_started ON routine_runs (started);

-- +goose Down
CREATE TABLE routines_new (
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
INSERT INTO routines_new SELECT * FROM routines WHERE kind != 'unused';
CREATE TABLE routine_runs_new (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  routine_id INTEGER NOT NULL REFERENCES routines_new (id) ON DELETE CASCADE,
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
INSERT INTO routine_runs_new SELECT * FROM routine_runs WHERE routine_id IN (SELECT id FROM routines_new);
-- ids are never used again (a run's item is R-<routine id>), so the counters move too
UPDATE sqlite_sequence SET seq = (SELECT o.seq FROM sqlite_sequence o WHERE o.name = 'routines') WHERE name = 'routines_new';
UPDATE sqlite_sequence SET seq = (SELECT o.seq FROM sqlite_sequence o WHERE o.name = 'routine_runs') WHERE name = 'routine_runs_new';
-- the runs go first: dropping routines would delete them
DROP TABLE routine_runs;
DROP TABLE routines;
ALTER TABLE routines_new RENAME TO routines;
ALTER TABLE routine_runs_new RENAME TO routine_runs;
CREATE UNIQUE INDEX routines_builtin ON routines (builtin) WHERE builtin != '';
CREATE INDEX routine_runs_routine ON routine_runs (routine_id, id);
CREATE INDEX routine_runs_started ON routine_runs (started);
