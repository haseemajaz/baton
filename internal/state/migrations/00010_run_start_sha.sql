-- +goose Up
-- The commit a run started from. Recovery imports a bundle the runner left
-- for a run that ended while Baton was down; the import checks that the
-- branch descends from this commit.
ALTER TABLE runs ADD COLUMN start_sha TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE runs DROP COLUMN start_sha;
