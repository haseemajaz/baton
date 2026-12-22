-- +goose Up
-- Server role: home moves a satellite announced with /api/sat/home/move and
-- the server has not cloned yet. Only that handler writes here, so a key a
-- device put into project_keys through a batch can never be cloned. A move
-- left half-done by the upgrade is repeated with `baton home move`.
CREATE TABLE home_moves (
  key TEXT PRIMARY KEY,
  device TEXT NOT NULL,
  local_id TEXT NOT NULL,
  created INT NOT NULL
);

-- +goose Down
DROP TABLE home_moves;
