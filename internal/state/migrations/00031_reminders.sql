-- +goose Up
-- One-off reminder messages to the owner (T-79). sent_at and cancelled_at are 0 while pending.
CREATE TABLE reminders (
    id           INTEGER PRIMARY KEY,
    project_id   TEXT NOT NULL DEFAULT '',
    item_id      TEXT NOT NULL DEFAULT '',
    text         TEXT NOT NULL,
    due_at       INTEGER NOT NULL,
    created_at   INTEGER NOT NULL,
    created_by   TEXT NOT NULL DEFAULT '',
    sent_at      INTEGER NOT NULL DEFAULT 0,
    cancelled_at INTEGER NOT NULL DEFAULT 0,
    -- why the last send failed, in Baton's own words (never an address or a secret); '' = it did not
    failure      TEXT NOT NULL DEFAULT ''
);

-- +goose Down
DROP TABLE reminders;
