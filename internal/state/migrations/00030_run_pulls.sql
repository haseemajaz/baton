-- +goose Up
-- The Forgejo pull request of a run branch (T-77, server role): repo is 'owner/name' the number belongs to,
-- run_id and item_id the run it was last checked for, seen the review text already dealt with
-- (space-separated: r<review id> for a review body, c<comment id> for a line comment). pending_run and
-- pending_keys mark a send-back in flight, so a crash cannot deliver it twice.
CREATE TABLE run_pulls (
    project_id TEXT NOT NULL,
    branch     TEXT NOT NULL,
    repo       TEXT NOT NULL,
    number     INTEGER NOT NULL,
    run_id     TEXT NOT NULL,
    item_id    TEXT NOT NULL DEFAULT '',
    seen       TEXT NOT NULL DEFAULT '',
    pending_run  TEXT NOT NULL DEFAULT '',
    pending_keys TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (project_id, branch)
);

-- +goose Down
DROP TABLE run_pulls;
