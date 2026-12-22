-- +goose Up
-- Server role: the latest state each satellite sent per kind and key
-- (sessions, projects, items, runs, gate results, totals). Usage rows and
-- brain events go into the server's own usage and brain_events tables.
CREATE TABLE sat_state (
  device TEXT NOT NULL,
  kind TEXT NOT NULL,
  key TEXT NOT NULL,
  payload TEXT NOT NULL,
  updated INT NOT NULL,
  PRIMARY KEY (device, kind, key)
);

-- +goose Down
DROP TABLE sat_state;
