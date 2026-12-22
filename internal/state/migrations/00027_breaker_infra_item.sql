-- +goose Up
-- The item whose run failed (T-64): the global breaker counts each item once per window. '' = not known
-- (rows from before this), each counted on its own.
ALTER TABLE breaker_infra ADD COLUMN item_id TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE breaker_infra DROP COLUMN item_id;
