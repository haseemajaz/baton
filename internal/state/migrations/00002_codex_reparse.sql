-- +goose Up
-- Codex usage used to count every re-emitted token_count event. Forget the
-- Codex file state so each rollout is re-parsed once; the ingester then
-- deletes the rows stored for repeated events.
DELETE FROM usage_files WHERE path LIKE '%rollout-%.jsonl%';

-- +goose Down
SELECT 1;
