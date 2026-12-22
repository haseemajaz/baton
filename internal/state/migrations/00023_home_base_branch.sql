-- +goose Up
-- Server role: the branch Baton works on for a server-homed project: the clone's
-- checked-out branch, the base of every run branch, the merge target and the
-- branch bookkeeping commits go to. Baton-created repos and every row from before
-- this column use main; an adopted existing Forgejo repo uses its default branch
-- as Forgejo reported it at adoption (T-49).
ALTER TABLE project_home ADD COLUMN base_branch TEXT NOT NULL DEFAULT 'main';
-- A pending home move carries the base branch the server answered the Mac with, so
-- the clone that follows uses exactly that branch instead of asking Forgejo again.
ALTER TABLE home_moves ADD COLUMN base_branch TEXT NOT NULL DEFAULT 'main';
-- Unix time the server started cloning this move's repo (0 = not cloning). A move being cloned
-- is not cancellable: removing it mid-clone would leave a half-homed project.
ALTER TABLE home_moves ADD COLUMN cloning_at INT NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE home_moves DROP COLUMN cloning_at;
ALTER TABLE home_moves DROP COLUMN base_branch;
ALTER TABLE project_home DROP COLUMN base_branch;
