package satellite

import (
	"database/sql"
	"fmt"
	"log/slog"
	"math"
	"time"

	"baton/internal/dispatch"
	"baton/internal/spending"
	"baton/internal/state"
)

// execer is a *sql.DB or *sql.Tx.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// storeSpend records the other side's spend. A report for an older day than
// the stored one is ignored, so a late replay never lowers today's value.
func storeSpend(x execer, device string, sp Spend, now time.Time) error {
	if _, err := time.Parse("2006-01-02", sp.Day); err != nil {
		return badRequest{fmt.Errorf("spend day %q: want YYYY-MM-DD", sp.Day)}
	}
	if sp.USD < 0 || sp.CodexRuns < 0 || sp.Reserved < 0 {
		return badRequest{fmt.Errorf("spend for %s is negative", sp.Day)}
	}
	if sp.MonthUSD < 0 {
		return badRequest{fmt.Errorf("month spend for %s is negative", sp.Month)}
	}
	if sp.Month != "" {
		if _, err := time.Parse("2006-01", sp.Month); err != nil {
			return badRequest{fmt.Errorf("spend month %q: want YYYY-MM", sp.Month)}
		}
	}
	_, err := x.Exec(`INSERT INTO remote_spend (device, day, usd, codex_runs, reserved, month, month_usd, updated) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(device) DO UPDATE SET day = excluded.day, usd = excluded.usd, codex_runs = excluded.codex_runs,
			reserved = excluded.reserved, month = excluded.month, month_usd = excluded.month_usd, updated = excluded.updated
		WHERE excluded.day >= remote_spend.day`, device, sp.Day, sp.USD, sp.CodexRuns, sp.Reserved, sp.Month, sp.MonthUSD, now.Unix())
	if err != nil {
		return fmt.Errorf("store spend of %s: %w", device, err)
	}
	return nil
}

// External returns the other side's spend for a day, for
// dispatch.Dispatcher.External: on the server the sum over satellites, on
// the Mac the server's. Spend includes what the other side reserved for its
// running runs. A side that went offline counts at its last report for that
// day; a report for another day counts as nothing. An unreadable table
// counts as an exhausted pool.
func External(db *state.DB) func(day string) (usd float64, codexRuns int) {
	return func(day string) (float64, int) {
		var usd float64
		var runs int
		err := db.QueryRow(`SELECT COALESCE(SUM(usd + reserved), 0), COALESCE(SUM(codex_runs), 0) FROM remote_spend WHERE day = ?`, day).Scan(&usd, &runs)
		if err != nil {
			// Fail closed: an unreadable pool blocks new runs instead of overspending.
			slog.Warn("satellite: remote spend unreadable, pool treated as exhausted", "error", err)
			return math.MaxFloat64 / 4, math.MaxInt32
		}
		return usd, runs
	}
}

// ExternalMonth returns the other side's spend for a month, for
// dispatch.Dispatcher.ExternalMonth: its month total plus what it reserved
// for running runs when its report is for day. A side that never sent a
// month counts as nothing; an unreadable table as an exhausted pool.
func ExternalMonth(db *state.DB) func(month, day string) float64 {
	return func(month, day string) float64 {
		var usd float64
		err := db.QueryRow(`SELECT COALESCE(SUM(month_usd + CASE WHEN day = ? THEN reserved ELSE 0 END), 0)
			FROM remote_spend WHERE month = ?`, day, month).Scan(&usd)
		if err != nil {
			slog.Warn("satellite: remote month spend unreadable, pool treated as exhausted", "error", err)
			return math.MaxFloat64 / 4
		}
		return usd
	}
}

// ownSpend is one side's spend for the pool at now.
func ownSpend(db *state.DB, now time.Time, loc *time.Location, own func(time.Time) (float64, int)) Spend {
	if own == nil {
		own = func(t time.Time) (float64, int) { return dispatch.SpentToday(db, t) }
	}
	now = now.In(loc) // the budget day starts at midnight in the budget zone, on both sides
	usd, runs := own(now)
	return Spend{Day: spending.DayOf(now, loc), USD: usd, CodexRuns: runs, Reserved: dispatch.ReservedUSD(db),
		Month: spending.MonthOf(now, loc), MonthUSD: dispatch.SpentMonth(db, now, loc)}
}

// MonthMissing lists the devices (by name) whose spend report (one row per
// device) has no month: an older Mac build. The monthly budget counts them as $0, which
// the UI says.
func MonthMissing(db *state.DB) ([]string, error) {
	rows, err := db.Query(`SELECT COALESCE(d.name, r.device) FROM remote_spend r
		JOIN devices d ON d.id = r.device AND COALESCE(d.revoked, 0) = 0
		WHERE r.month = '' ORDER BY 1`)
	if err != nil {
		return nil, fmt.Errorf("remote spend: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
