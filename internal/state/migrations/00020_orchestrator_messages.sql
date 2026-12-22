-- +goose Up
-- Ask, the one chat (server role): the owner's messages and the orchestrator's
-- answers. An assistant row carries the validated proposal as JSON and how
-- acting on it went; cost_usd is what the model call cost (the daily cap sums
-- it). A thread is a string; "Clear" starts a new one. 'applying' is the claim
-- an Apply makes before it files anything: a card is acted on at most once.
CREATE TABLE orchestrator_messages (
  id INTEGER PRIMARY KEY,
  thread TEXT NOT NULL,
  role TEXT NOT NULL CHECK (role IN ('user', 'assistant')),
  text TEXT NOT NULL,
  proposal TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL DEFAULT '' CHECK (state IN ('', 'proposed', 'filed', 'started', 'applying', 'dismissed')),
  result TEXT NOT NULL DEFAULT '',
  source TEXT NOT NULL DEFAULT '',
  cost_usd REAL NOT NULL DEFAULT 0,
  created INTEGER NOT NULL
);
CREATE INDEX orchestrator_messages_thread ON orchestrator_messages (thread, id);
CREATE INDEX orchestrator_messages_created ON orchestrator_messages (created);

-- +goose Down
DROP TABLE orchestrator_messages;
