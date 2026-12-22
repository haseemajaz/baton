-- +goose Up
-- Why a run ended without a verdict on the agent's work (T-85): 'requeued' (Baton put the item back to
-- Ready after an infrastructure failure or a restart), 'stopped' (the owner stopped it), 'already_done'
-- (the work was on the base branch already), 'rebase' (sent back only to bring its branch up to date);
-- '' = none of these. state_at is when the state changed after the run had ended (0 = never).
ALTER TABLE runs ADD COLUMN cause TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN state_at INTEGER NOT NULL DEFAULT 0;
UPDATE runs SET cause = 'already_done' WHERE state = 'failed' AND reason LIKE 'no commit: the agent says the work is already on %';
UPDATE runs SET cause = 'requeued' WHERE state = 'failed' AND (reason LIKE '%(infrastructure failure; requeued)'
    OR (reason LIKE 'run interrupted%' AND EXISTS (SELECT 1 FROM events e WHERE e.kind = 'run_requeued' AND e.text LIKE '%(run ' || runs.id || ')')));

-- +goose Down
ALTER TABLE runs DROP COLUMN state_at;
ALTER TABLE runs DROP COLUMN cause;
