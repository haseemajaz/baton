-- +goose Up
-- Server role: the SSH URL of a server-homed project's forgejo remote. The
-- poll hands it to the Mac, which re-points its own forgejo remote when
-- `baton home rekey` moved the project to another repo. '' = unknown (rows
-- from before this column): the Mac then leaves its remote alone.
ALTER TABLE project_home ADD COLUMN clone_url TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE project_home DROP COLUMN clone_url;
