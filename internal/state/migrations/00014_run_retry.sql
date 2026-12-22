-- +goose Up
-- The run an automatic retry repeats ('' = a first attempt). A transient
-- failure (timeout, rate limit, network, engine crash before any commit) is
-- retried once; a run with retry_of set is never retried again.
ALTER TABLE runs ADD COLUMN retry_of TEXT NOT NULL DEFAULT '';
CREATE INDEX runs_retry_of ON runs (retry_of) WHERE retry_of != '';

-- +goose Down
DROP INDEX runs_retry_of;
ALTER TABLE runs DROP COLUMN retry_of;
