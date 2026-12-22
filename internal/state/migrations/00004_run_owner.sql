-- +goose Up
-- The baton process that started a run owns it until the run ends, through
-- the agent and the gates. Recovery in another process checks this pid, not
-- only the agent's, so a run in its gate phase is not failed under its owner.
ALTER TABLE runs ADD COLUMN owner_pid INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE runs DROP COLUMN owner_pid;
