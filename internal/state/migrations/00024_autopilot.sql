-- +goose Up
-- Autopilot (T-51). autopilot_projects holds the per-project auto-merge opt-in (default off, no
-- row = off) with its limits: deny_globs is a newline-separated list ('' = the built-in defaults),
-- the limits 0 = the defaults. enabled_by and enabled_at record the passkey-session decision.
-- production: NULL = derived from the project's base branch (not main or dev = a production line),
-- 0/1 = the owner's explicit setting. production_ack is the branch the owner confirmed, in a passkey
-- session, that Baton may merge into without asking (the second confirmation of a production line);
-- it is cleared when auto-merge is turned off and no longer counts when the base branch is another.
-- auth_sessions.passkey_at is the time of the session's latest passkey assertion (its login when it
-- signed in with a passkey, or a step-up): the autopilot switches need one from the last 5 minutes.
-- autopilot_reviews has one row per run the autopilot has judged: the outcome, the reviewer's
-- findings (display only) and whether it merged; a row that is not final (capped) is judged again.
CREATE TABLE autopilot_projects (
  project_id TEXT PRIMARY KEY,
  auto_merge INTEGER NOT NULL DEFAULT 0,
  deny_globs TEXT NOT NULL DEFAULT '',
  max_diff_lines INTEGER NOT NULL DEFAULT 0,
  max_files INTEGER NOT NULL DEFAULT 0,
  daily_cap INTEGER NOT NULL DEFAULT 0,
  enabled_by TEXT NOT NULL DEFAULT '',
  enabled_at INTEGER NOT NULL DEFAULT 0,
  production INTEGER,
  production_ack TEXT NOT NULL DEFAULT '',
  production_ack_by TEXT NOT NULL DEFAULT '',
  production_ack_at INTEGER NOT NULL DEFAULT 0
);

ALTER TABLE auth_sessions ADD COLUMN passkey_at INTEGER NOT NULL DEFAULT 0;

CREATE TABLE autopilot_reviews (
  run_id TEXT PRIMARY KEY,
  project_id TEXT NOT NULL,
  item_id TEXT NOT NULL,
  outcome TEXT NOT NULL,
  final INTEGER NOT NULL DEFAULT 1,
  detail TEXT NOT NULL DEFAULT '',
  findings TEXT NOT NULL DEFAULT '[]',
  reviewer_run TEXT NOT NULL DEFAULT '',
  usd REAL NOT NULL DEFAULT 0,
  merged INTEGER NOT NULL DEFAULT 0,
  at INTEGER NOT NULL,
  -- the merge commit of an auto-merge (for Revert) and who reverted it, when
  merge_commit TEXT NOT NULL DEFAULT '',
  reverted_at INTEGER NOT NULL DEFAULT 0,
  reverted_by TEXT NOT NULL DEFAULT '',
  -- the branch tip the run was judged at, and the tip the reviewer approved: a merge lands only
  -- that tip, so a branch that moved after the review is never merged unseen
  reviewed_tip TEXT NOT NULL DEFAULT '',
  approved_tip TEXT NOT NULL DEFAULT ''
);
CREATE INDEX autopilot_reviews_project ON autopilot_reviews (project_id, at);

-- +goose Down
ALTER TABLE auth_sessions DROP COLUMN passkey_at;
DROP TABLE autopilot_reviews;
DROP TABLE autopilot_projects;
