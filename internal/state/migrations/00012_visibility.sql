-- +goose Up
-- Plan limit readings (Claude status line, Codex rate_limits): the latest per
-- tool, source and limit id. source '' = this machine; a device id (server
-- role: sent by a satellite); 'server' (satellite role: sent by the server).
-- windows is a JSON array of {name, used_pct, window_min, resets_at}.
CREATE TABLE plan_limits (
  tool TEXT NOT NULL,
  source TEXT NOT NULL DEFAULT '',
  limit_id TEXT NOT NULL DEFAULT '',
  ts INTEGER NOT NULL,
  via TEXT NOT NULL DEFAULT '',
  windows TEXT NOT NULL DEFAULT '[]',
  PRIMARY KEY (tool, source, limit_id)
);

-- Monthly budget pool: the other side's spend this month.
ALTER TABLE remote_spend ADD COLUMN month TEXT NOT NULL DEFAULT '';
ALTER TABLE remote_spend ADD COLUMN month_usd REAL NOT NULL DEFAULT 0;

-- Server role: the satellite a usage row came from ('' = this machine).
ALTER TABLE usage ADD COLUMN device TEXT NOT NULL DEFAULT '';
UPDATE usage SET device = substr(msg_key, 1, 10)
  WHERE msg_key GLOB 'd-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]:*';

-- +goose Down
ALTER TABLE usage DROP COLUMN device;
ALTER TABLE remote_spend DROP COLUMN month_usd;
ALTER TABLE remote_spend DROP COLUMN month;
DROP TABLE plan_limits;
