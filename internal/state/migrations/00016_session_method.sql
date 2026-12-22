-- +goose Up
-- How a browser session signed in: passkey, totp or recovery ('' = before this column).
-- Changing connector secrets needs a passkey session.
ALTER TABLE auth_sessions ADD COLUMN method TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE auth_sessions DROP COLUMN method;
