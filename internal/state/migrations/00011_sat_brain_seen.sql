-- +goose Up
-- Server role: the brain events a satellite sent with their local id, so a
-- replay (`baton satellite backfill`) stores each event once. The epoch is
-- the satellite database's outbox epoch: a reset Mac database numbers its
-- events from 1 again under a new epoch. event_id is the server's
-- brain_events row; a row an older satellite sent without an id is claimed
-- by the first replay of the same event.
CREATE TABLE sat_brain_seen (
  device TEXT NOT NULL,
  epoch TEXT NOT NULL,
  local_id INTEGER NOT NULL,
  event_id INTEGER NOT NULL,
  PRIMARY KEY (device, epoch, local_id)
);
CREATE INDEX sat_brain_seen_event ON sat_brain_seen (event_id);

-- +goose Down
DROP TABLE sat_brain_seen;
