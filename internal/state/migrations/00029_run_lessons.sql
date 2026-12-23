-- +goose Up
-- What was learned from each finished agent run (T-78). One row per run, claimed before the reader
-- starts: outcome is 'claimed' (being read, or interrupted), 'waiting' (to be read again, not before
-- retry_after), 'proposed', 'nothing' or 'failed'; tries counts the paid or failed attempts; lessons is
-- a JSON list of the texts proposed and skill the name of the proposed skill; the decision ids are
-- items of baton's own backlog.
CREATE TABLE run_lessons (
    run_id TEXT PRIMARY KEY,
    at INTEGER NOT NULL,
    reader_run TEXT NOT NULL DEFAULT '',
    outcome TEXT NOT NULL,
    detail TEXT NOT NULL DEFAULT '',
    lessons TEXT NOT NULL DEFAULT '[]',
    skill TEXT NOT NULL DEFAULT '',
    lessons_ref TEXT NOT NULL DEFAULT '',
    skill_ref TEXT NOT NULL DEFAULT '',
    tries INTEGER NOT NULL DEFAULT 0,
    retry_after INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX run_lessons_at ON run_lessons (at);

-- +goose Down
DROP TABLE run_lessons;
