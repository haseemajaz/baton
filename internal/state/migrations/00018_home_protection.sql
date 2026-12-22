-- +goose Up
-- Server role: the last branch-protection check of a server-homed repo's
-- default branch (made when the home move cloned it, repeated from Setup).
-- protection_checked is a unix time, 0 = never checked (moved before the check
-- existed); protection_note is what the owner has to do ('' = protected).
ALTER TABLE project_home ADD COLUMN protection_checked INT NOT NULL DEFAULT 0;
ALTER TABLE project_home ADD COLUMN protection_note TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE project_home DROP COLUMN protection_note;
ALTER TABLE project_home DROP COLUMN protection_checked;
