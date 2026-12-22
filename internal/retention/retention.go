// Package retention bounds the growth of Baton's SQLite database: old rows of the
// activity tables are deleted and the file is compacted. It runs in the weekly job
// (`baton prune`). Agent logs and bundles are the runner's own files and are
// removed by the runner (internal/runner), not here.
package retention

import (
	"errors"
	"fmt"
	"time"

	"baton/internal/state"
)

// Tables whose rows are pure history: events (the activity feed) and brain_events
// (which notes sessions read and wrote). Nothing reads them past the retention
// window except charts of the last weeks.
var historyTables = []string{"events", "brain_events"}

// vacuumShare: the database is compacted when at least this share of its pages is free.
// VACUUM rewrites the whole file under an exclusive lock, so writers (baton serve) wait
// for its duration (busy_timeout is 5 s; a database of a few hundred MB takes seconds).
const vacuumShare = 0.20

// Result says what a run did.
type Result struct {
	// Deleted counts the rows removed per table.
	Deleted map[string]int64
	// RolledUp counts the usage rows folded into daily rows (they are gone, their sums are kept).
	RolledUp int64
	// Vacuumed is true when the file was compacted (enough free pages).
	Vacuumed bool
}

// Prune deletes events, brain_events and routine_runs older than days (days <= 0: nothing is
// deleted) and then compacts the database (VACUUM) when at least a fifth of its pages
// are free; the WAL is truncated either way. VACUUM needs free disk of about the
// database's size and holds the write lock while it runs.
//
// The newest row of each table is always kept: ids are plain INTEGER PRIMARY KEY
// (no AUTOINCREMENT), so an emptied table would number from 1 again and break the
// id cursors of baton serve (live feed, overview).
func Prune(db *state.DB, now time.Time, days int) (Result, error) {
	return Run(db, now, Policy{EventDays: days})
}

// Policy says how long each kind of row stays; 0 keeps everything of that kind.
type Policy struct {
	// EventDays: events, brain_events and routine_runs.
	EventDays int
	// UsageRollupDays: usage rows older than this are folded into one row per day, tool,
	// session, project, model, device and priced/unpriced.
	UsageRollupDays int
	// UsageRowidLimit restricts the roll-up to rows with rowid <= the limit (satellite:
	// the export cursor, so a rolled-up row is never sent to the server twice); -1 = roll
	// up nothing (a satellite whose export has not started). 0 = no restriction.
	UsageRowidLimit int64
	// GateRunDays: gate_runs.
	GateRunDays int
	// SessionDays: sessions, agent_sessions and acknowledged satellite commands.
	SessionDays int
	// OutboxMax caps sat_outbox: the oldest rows beyond it are deleted.
	OutboxMax int
	// Location is the zone whose calendar days the usage roll-up groups by: the budget's
	// (spending.Location), so a folded day is the day the budget counts. nil = time.Local.
	Location *time.Location
}

// Run applies p: it deletes or folds what is older than its limit, then compacts the
// database as Prune says. Every step is one transaction of its own; a failing step
// returns its error after the others ran (a broken table must not stop the rest).
func Run(db *state.DB, now time.Time, p Policy) (Result, error) {
	res := Result{Deleted: map[string]int64{}}
	var errs []error
	days := p.EventDays
	if days > 0 {
		cutoff := now.AddDate(0, 0, -days).Unix()
		for _, t := range historyTables {
			r, err := db.Exec(`DELETE FROM `+t+` WHERE ts < ? AND id < (SELECT max(id) FROM `+t+`)`, cutoff) // t is from historyTables
			if err != nil {
				return res, fmt.Errorf("prune %s: %w", t, err)
			}
			n, err := r.RowsAffected()
			if err != nil {
				return res, fmt.Errorf("prune %s: %w", t, err)
			}
			res.Deleted[t] = n
		}
	}
	if days > 0 {
		// Routine firings are history too; the newest of each routine stays, so its last result is always there.
		r, err := db.Exec(`DELETE FROM routine_runs WHERE started < ? AND state != 'running' AND id NOT IN (SELECT max(id) FROM routine_runs GROUP BY routine_id)`,
			now.AddDate(0, 0, -days).Unix())
		if err != nil {
			return res, fmt.Errorf("prune routine_runs: %w", err)
		}
		n, err := r.RowsAffected()
		if err != nil {
			return res, fmt.Errorf("prune routine_runs: %w", err)
		}
		res.Deleted["routine_runs"] = n
	}
	if err := p.pruneRest(db, now, &res); err != nil {
		errs = append(errs, err)
	}
	var free, pages int64
	if err := db.QueryRow(`PRAGMA freelist_count`).Scan(&free); err != nil {
		return res, fmt.Errorf("freelist: %w", err)
	}
	if err := db.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		return res, fmt.Errorf("page count: %w", err)
	}
	if pages > 0 && float64(free)/float64(pages) >= vacuumShare {
		if _, err := db.Exec(`VACUUM`); err != nil {
			return res, fmt.Errorf("vacuum: %w", err)
		}
		res.Vacuumed = true
	}
	// A busy WAL (the server writes) is not an error: the checkpoint is best effort.
	_, _ = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return res, errors.Join(errs...)
}
