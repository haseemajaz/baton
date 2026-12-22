-- +goose Up
-- Small durable auth state, for example the last accepted TOTP step (so a
-- code cannot be replayed after a restart). Never a secret.
CREATE TABLE auth_meta (
  key TEXT PRIMARY KEY,
  value TEXT
);

-- +goose Down
DROP TABLE auth_meta;
