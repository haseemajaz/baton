-- +goose Up
-- Production hardening B (T-56).
-- breaker_projects: consecutive failed runs per project (a run that reached In review resets it);
-- skip_until is when a project that reached the limit is dispatched again (0 = not skipped).
-- breaker_infra: infrastructure failures (engine/API, runner, Forgejo, host) of the recent past, for
-- the global breaker's window. The global breaker's own state is the setting breaker_global.
CREATE TABLE breaker_projects (
  project_id TEXT PRIMARY KEY,
  consecutive INTEGER NOT NULL DEFAULT 0,
  last_reason TEXT NOT NULL DEFAULT '',
  last_at INTEGER NOT NULL DEFAULT 0,
  skip_until INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE breaker_infra (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  at INTEGER NOT NULL,
  project_id TEXT NOT NULL,
  reason TEXT NOT NULL
);
CREATE INDEX breaker_infra_at ON breaker_infra (at);

-- item_retries: an item put back to Ready after an infrastructure failure waits until retry_after
-- (infra_failures counts them, bounded by dispatch.breaker.retry_max); restart_requeues counts the
-- times a restart interrupted its run and it was requeued (once only). The row goes when a run of
-- the item reaches In review.
CREATE TABLE item_retries (
  project_id TEXT NOT NULL,
  item_id TEXT NOT NULL,
  infra_failures INTEGER NOT NULL DEFAULT 0,
  retry_after INTEGER NOT NULL DEFAULT 0,
  restart_requeues INTEGER NOT NULL DEFAULT 0,
  reason TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (project_id, item_id)
);

-- budget_alerts: a Telegram alert is sent once per scope ('day', 'month', 'halt:day', ...),
-- period (the day or month in the budget zone) and threshold (percent).
CREATE TABLE budget_alerts (
  scope TEXT NOT NULL,
  period TEXT NOT NULL,
  threshold INTEGER NOT NULL,
  at INTEGER NOT NULL,
  PRIMARY KEY (scope, period, threshold)
);

-- remote_branch_deletes: agent branches to delete on Forgejo after a merge or discard; a failure
-- stays here and is retried by the sync loop. kind 'merged' deletes only once the branch is part of
-- base_branch on Forgejo; 'discarded' at once.
CREATE TABLE remote_branch_deletes (
  project_id TEXT NOT NULL,
  branch TEXT NOT NULL,
  kind TEXT NOT NULL,
  base_branch TEXT NOT NULL DEFAULT '',
  -- the tip Forgejo had when the deletion was queued: a branch whose tip moved since (a later run of the
  -- same item reused the name) is not deleted
  tip TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (project_id, branch)
);

-- project_agent_web: projects whose unattended runs may use WebFetch and WebSearch (and reach any
-- public host through the egress proxy). No row = not allowed. Set in a passkey session.
CREATE TABLE project_agent_web (
  project_id TEXT PRIMARY KEY,
  allowed INTEGER NOT NULL DEFAULT 0,
  set_by TEXT NOT NULL DEFAULT '',
  set_at INTEGER NOT NULL DEFAULT 0
);

-- +goose Down
DROP TABLE project_agent_web;
DROP TABLE remote_branch_deletes;
DROP TABLE budget_alerts;
DROP TABLE item_retries;
DROP TABLE breaker_infra;
DROP TABLE breaker_projects;
