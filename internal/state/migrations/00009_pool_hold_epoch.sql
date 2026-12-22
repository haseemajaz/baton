-- +goose Up
-- Budget pool: the other side's running runs (their caps) count too.
ALTER TABLE remote_spend ADD COLUMN reserved REAL NOT NULL DEFAULT 0;

-- Server role: agents of a project homed here start only after the owner
-- allows them in the browser. Projects already homed here are held too:
-- none of them was allowed by a browser action yet.
ALTER TABLE project_home ADD COLUMN dispatch_hold INT NOT NULL DEFAULT 0;
UPDATE project_home SET dispatch_hold = 1 WHERE home = 'server';

-- Satellite batches are deduplicated per (device, epoch, seq): a Mac whose
-- database was reset starts a new epoch, so its restarted seqs are not
-- taken for duplicates. Rows from before have the empty epoch.
CREATE TABLE sat_seen_new (
  device TEXT,
  epoch TEXT NOT NULL DEFAULT '',
  seq INT,
  PRIMARY KEY (device, epoch, seq)
);
INSERT INTO sat_seen_new (device, epoch, seq) SELECT device, '', seq FROM sat_seen;
DROP TABLE sat_seen;
ALTER TABLE sat_seen_new RENAME TO sat_seen;

-- +goose Down
CREATE TABLE sat_seen_old (
  device TEXT,
  seq INT,
  PRIMARY KEY (device, seq)
);
INSERT OR IGNORE INTO sat_seen_old (device, seq) SELECT device, seq FROM sat_seen;
DROP TABLE sat_seen;
ALTER TABLE sat_seen_old RENAME TO sat_seen;
ALTER TABLE project_home DROP COLUMN dispatch_hold;
ALTER TABLE remote_spend DROP COLUMN reserved;
