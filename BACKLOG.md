# Backlog

## Needs decision
- [ ] D-1 Sample decision: which storage should the sample service use? p2
  Context: the sample items below show the format; delete them when you start.
  Options: (a) SQLite; (b) PostgreSQL.
  Recommendation: (a), one file and no server to run.

## Ready
- [ ] T-1 Sample task: add a health endpoint p2 #api @agent size:s
  Context: `GET /healthz` returns 200 and `ok`; add a test.

## In progress

## In review

## Blocked
- [ ] T-2 Sample blocked task: nightly backup p3 #ops  Blocked: needs a backup user with read access

## Done
- [x] T-3 Sample finished task: pin the dependencies p3  Evidence: `make check` green, commit abc1234
