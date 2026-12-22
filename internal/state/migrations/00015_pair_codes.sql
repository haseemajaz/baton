-- +goose Up
-- One-time pairing codes for new satellites (Add device in the UI). Only the
-- SHA-256 of a code is kept; a code is valid 10 minutes and used once.
CREATE TABLE pair_codes (
  hash TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  created INT NOT NULL,
  expires INT NOT NULL,
  used INT NOT NULL DEFAULT 0,
  device_id TEXT NOT NULL DEFAULT '',
  created_by TEXT NOT NULL DEFAULT ''
);
-- Failed code redemptions, for the lockout (many failures in 15 minutes).
CREATE TABLE pair_failures (
  ts INT NOT NULL
);

-- +goose Down
DROP TABLE pair_failures;
DROP TABLE pair_codes;
