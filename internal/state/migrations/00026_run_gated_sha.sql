-- +goose Up
-- The commit a run's gate judged (T-69): Baton's secret and TLS scans ran on it in a repository Baton
-- controls, and only it may be merged. '' = not gated (older runs, failed gates).
ALTER TABLE runs ADD COLUMN gated_sha TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE runs DROP COLUMN gated_sha;
