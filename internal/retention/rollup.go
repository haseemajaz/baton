package retention

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"baton/internal/state"
)

// pruneRest applies the parts of the policy beyond the activity tables: the usage
// roll-up, gate runs, sessions, acknowledged commands and the satellite outbox.
func (p Policy) pruneRest(db *state.DB, now time.Time, res *Result) error {
	var errs []error
	del := func(table, query string, args ...any) {
		r, err := db.Exec(query, args...)
		if err != nil {
			errs = append(errs, fmt.Errorf("prune %s: %w", table, err))
			return
		}
		n, _ := r.RowsAffected()
		res.Deleted[table] += n
	}
	if p.UsageRollupDays > 0 && p.UsageRowidLimit >= 0 {
		n, err := rollUpUsage(db, now.AddDate(0, 0, -p.UsageRollupDays).Unix(), p.UsageRowidLimit, p.Location)
		res.RolledUp = n
		if err != nil {
			errs = append(errs, err)
		}
	}
	if p.GateRunDays > 0 {
		// Each project's latest run (all its check rows, which share a ts) stays: the project view,
		// the MCP gate status and the satellite export show it however old it is.
		del("gate_runs", `DELETE FROM gate_runs WHERE ts < ? AND ts < (SELECT max(g.ts) FROM gate_runs g WHERE g.project_id = gate_runs.project_id)`,
			now.AddDate(0, 0, -p.GateRunDays).Unix())
	}
	if p.SessionDays > 0 {
		cutoff := now.AddDate(0, 0, -p.SessionDays)
		// Each project's latest session stays: it is the project's "last activity" in the UI.
		del("sessions", `DELETE FROM sessions WHERE ended < ? AND (project_id = '' OR ended < (SELECT max(s.ended) FROM sessions s WHERE s.project_id = sessions.project_id))`, cutoff.Unix())
		del("agent_sessions", `DELETE FROM agent_sessions WHERE last_seen < ?`, cutoff.UnixMilli())
		del("sat_commands", `DELETE FROM sat_commands WHERE COALESCE(acked, 0) > 0 AND acked < ?`, cutoff.Unix())
	}
	if p.OutboxMax > 0 {
		// Rows leave the outbox once the server has stored them: a long outage is the only way to get
		// past the cap, and then only the oldest usage, session and brain-event items go. A withdraw
		// (a privacy promise) and the state snapshots never do (the same rule as satellite.Outbox.Cap,
		// which the push loop applies every 15 s and which also queues the "dropped" notice).
		del("sat_outbox", `DELETE FROM sat_outbox WHERE seq IN (SELECT seq FROM sat_outbox WHERE kind IN ('usage', 'session', 'brain_event')
			ORDER BY seq LIMIT MAX(0, (SELECT count(*) FROM sat_outbox) - ?))`, p.OutboxMax)
	}
	return errors.Join(errs...)
}

// usageGroup is one (tool, session, project, model, device, day, priced) group of usage
// rows older than the cutoff.
type usageGroup struct {
	keep                                       int64 // rowid that stays and takes the sums
	tool, session, project, model, device, day string
	priced                                     bool
	ts                                         int64
	input, output, c5, c1, cr                  int64
	usd                                        float64
}

// rollupChunk is how many groups one transaction folds: the write lock is held for a moment
// at a time, so `baton serve` (which writes usage as transcripts are read) is never blocked
// for long, and a failure loses one chunk, not the whole run.
const rollupChunk = 100

// rollupRetries is how often a chunk is tried again when the database is busy.
const rollupRetries = 5

// afterRollupScan runs between finding the groups and folding them (tests commit from a
// second connection there, as `baton serve` does).
var afterRollupScan func()

// rollupCand is one (tool, session, project, model, device, priced, local day) group that
// may hold several old rows; the day is [from, to) in unix seconds.
type rollupCand struct {
	tool, session, project, model, device string
	priced                                bool
	day                                   string
	from, to                              int64
}

// rollUpUsage folds the usage rows older than cutoff into one row per group: sums are exact,
// the message count is lost (nothing reads it). The row that stays is the group's oldest,
// updated in place: its rowid is unchanged, so a satellite's export cursor, which only reads
// rowids above it, never sends it again. rowidLimit > 0 leaves the rows above it alone (not
// exported yet). It returns how many rows are gone.
//
// Locking: baton serve writes the same file from another process. A transaction that reads
// first and writes later fails with SQLITE_BUSY_SNAPSHOT (517) when serve commits in
// between, which busy_timeout does not retry. So the groups are only listed first (no
// transaction), and each chunk of them is folded in a transaction that takes the write
// lock at once (BEGIN IMMEDIATE) and reads its rows under it, so the sums are those of the
// rows it deletes. A busy database is retried a few times; a chunk that still fails ends
// the run with its error, the chunks before it stay folded, and the next run goes on
// (a row that arrives late into a folded group is simply folded in then: the group's oldest
// row is the roll-up row).
//
// A transcript that is read again from the start after its messages were folded would add
// them a second time; Claude and Codex transcripts are append-only and the ingester reads
// each from its stored offset, so only a deliberate re-ingest (or `baton satellite backfill`
// of history older than the window) can do that.
func rollUpUsage(db *state.DB, cutoff, rowidLimit int64, loc *time.Location) (int64, error) {
	limit := rowidLimit
	if limit == 0 {
		limit = 1<<62 - 1
	}
	if loc == nil {
		loc = time.Local
	}
	cands, err := rollupCandidates(db, cutoff, limit, loc)
	if err != nil {
		return 0, err
	}
	if afterRollupScan != nil {
		afterRollupScan()
	}
	if len(cands) == 0 {
		return 0, nil
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, fmt.Errorf("roll up usage: %w", err)
	}
	defer func() { _ = conn.Close() }()
	var removed int64
	for chunk := range slices.Chunk(cands, rollupChunk) {
		var n int64
		for attempt := 0; ; attempt++ {
			n, err = foldChunk(ctx, conn, chunk, cutoff, limit)
			if err == nil || !isBusy(err) || attempt >= rollupRetries {
				break
			}
			time.Sleep(time.Duration(attempt+1) * 200 * time.Millisecond)
		}
		if err != nil {
			return removed, fmt.Errorf("roll up usage: %w", err)
		}
		removed += n
	}
	return removed, nil
}

// isBusy says whether err is SQLite's "database is locked" in any of its forms (SQLITE_BUSY,
// SQLITE_BUSY_SNAPSHOT, SQLITE_LOCKED).
func isBusy(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "database is locked") || strings.Contains(m, "sqlite_busy") || strings.Contains(m, "table is locked")
}

// rollupCandidates lists the groups with old rows. Days are the budget's calendar days (loc),
// which SQLite cannot compute for a named zone, so the day ranges of each (session, model...)
// are expanded here; a group of fewer than two rows is dropped when it is folded. A group that
// holds only roll-up rows is already folded and is not listed.
func rollupCandidates(db *state.DB, cutoff, limit int64, loc *time.Location) ([]rollupCand, error) {
	rows, err := db.Query(`SELECT tool, session, project_id, model, device, reported_usd > 0, min(ts), max(ts)
		FROM usage WHERE ts < ? AND rowid <= ? GROUP BY tool, session, project_id, model, device, reported_usd > 0
		HAVING count(*) > 1 AND sum(COALESCE(msg_key, '') NOT LIKE 'rollup:%') > 0`, cutoff, limit)
	if err != nil {
		return nil, fmt.Errorf("roll up usage: %w", err)
	}
	var cands []rollupCand
	for rows.Next() {
		var c rollupCand
		var lo, hi int64
		if err := rows.Scan(&c.tool, &c.session, &c.project, &c.model, &c.device, &c.priced, &lo, &hi); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("roll up usage: %w", err)
		}
		d := time.Unix(lo, 0).In(loc)
		d = time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc)
		for d.Unix() <= hi {
			next := d.AddDate(0, 0, 1)
			c.day, c.from, c.to = d.Format("2006-01-02"), d.Unix(), next.Unix()
			cands = append(cands, c)
			d = next
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("roll up usage: %w", err)
	}
	return cands, nil
}

// foldChunk folds the groups of one chunk in one transaction that holds the write lock from
// its first statement.
func foldChunk(ctx context.Context, conn *sql.Conn, chunk []rollupCand, cutoff, limit int64) (removed int64, err error) {
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		}
	}()
	for _, c := range chunk {
		n, err := foldGroup(ctx, conn, c, cutoff, limit)
		if err != nil {
			return 0, err
		}
		removed += n
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return 0, err
	}
	committed = true
	return removed, nil
}

// foldGroup reads the group's old rows under the lock and folds them into the oldest.
func foldGroup(ctx context.Context, conn *sql.Conn, c rollupCand, cutoff, limit int64) (int64, error) {
	rows, err := conn.QueryContext(ctx, `SELECT rowid, ts, input, output, cache_write5m, cache_write1h, cache_read, reported_usd
		FROM usage WHERE tool = ? AND session = ? AND project_id = ? AND model = ? AND device = ? AND (reported_usd > 0) = ?
		AND ts >= ? AND ts < ? AND ts < ? AND rowid <= ? ORDER BY rowid`,
		c.tool, c.session, c.project, c.model, c.device, c.priced, c.from, c.to, cutoff, limit)
	if err != nil {
		return 0, err
	}
	var ids []int64
	g := usageGroup{tool: c.tool, session: c.session, project: c.project, model: c.model, device: c.device, day: c.day, priced: c.priced}
	for rows.Next() {
		var id, ts, in, out, c5, c1, cr int64
		var usd float64
		if err := rows.Scan(&id, &ts, &in, &out, &c5, &c1, &cr, &usd); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if len(ids) == 0 {
			g.keep, g.ts = id, ts // the oldest row stays and takes the sums
		}
		g.ts = min(g.ts, ts)
		g.input += in
		g.output += out
		g.c5 += c5
		g.c1 += c1
		g.cr += cr
		g.usd += usd
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	if len(ids) < 2 {
		return 0, nil
	}
	// The others first: the kept row's new key may be an old roll-up row's.
	for _, id := range ids[1:] {
		if _, err := conn.ExecContext(ctx, `DELETE FROM usage WHERE rowid = ?`, id); err != nil {
			return 0, err
		}
	}
	if _, err := conn.ExecContext(ctx, `UPDATE usage SET msg_key = ?, ts = ?, input = ?, output = ?, cache_write5m = ?, cache_write1h = ?, cache_read = ?, reported_usd = ?
		WHERE rowid = ?`, rollupKey(g), g.ts, g.input, g.output, g.c5, g.c1, g.cr, g.usd, g.keep); err != nil {
		return 0, err
	}
	return int64(len(ids) - 1), nil
}

// rollupKey is the msg_key of a folded row: unique per group, so a later run that finds
// more rows of the same group folds them into it.
func rollupKey(g usageGroup) string {
	flag := "0"
	if g.priced {
		flag = "1"
	}
	return fmt.Sprintf("rollup:%s:%s:%s:%s:%s:%s", g.day, g.model, flag, g.project, g.device, g.session)
}
