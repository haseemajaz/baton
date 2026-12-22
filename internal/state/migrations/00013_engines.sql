-- +goose Up
-- Multi-engine runs. runs.tool already holds the engine id (claude, codex,
-- gemini, antigravity, opencode); profile is the provider profile a Claude
-- run used (deepseek, openrouter; '' = Claude's own login), route says how
-- the dispatcher chose it ('' = the size's first choice, else which
-- fallback and why the ones before it were skipped).
-- Numbered 00013: 00012 is s3/visibility's (merge that branch first; goose refuses an older version applied after a newer one).
ALTER TABLE runs ADD COLUMN profile TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN route TEXT NOT NULL DEFAULT '';

-- Cost an engine reported for its usage rows (OpenCode, OpenRouter); 0 =
-- none, the price table prices the row.
ALTER TABLE usage ADD COLUMN reported_usd REAL NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE usage DROP COLUMN reported_usd;
ALTER TABLE runs DROP COLUMN route;
ALTER TABLE runs DROP COLUMN profile;
