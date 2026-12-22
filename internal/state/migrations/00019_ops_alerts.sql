-- +goose Up
-- Current operational problems (a unit failed, disk almost full, backup too old):
-- raised by `baton alert` (systemd OnFailure=) and `baton health`, cleared by a
-- later healthy `baton health` run. One row per problem; the UI shows the rows.
CREATE TABLE ops_alerts (
  name TEXT PRIMARY KEY,
  message TEXT NOT NULL,
  since INTEGER NOT NULL,
  updated INTEGER NOT NULL
);

-- +goose Down
DROP TABLE ops_alerts;
