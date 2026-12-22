// Package planlimits records the subscription plan limits Claude Code and
// Codex report (the 5-hour and weekly windows: used percentage and reset
// time) and tells the dispatcher when a tool must wait for a reset.
// Sources: Claude Code's status line input (`baton statusline`) and the
// rate_limits of Codex token_count events (usage ingest). A reading is kept
// per tool, source and limit id; the newest wins.
package planlimits

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// Tools with plan limits.
const (
	ToolClaude = "claude"
	ToolCodex  = "codex"
)

// Window names.
const (
	WindowFiveHour = "five_hour"
	WindowWeekly   = "weekly"
)

// How a reading was taken.
const (
	ViaStatusLine = "statusline"
	ViaCodexLog   = "codex_log"
)

// Thresholds in percent: the UI warns from WarnPct; the dispatcher starts
// no new run of a tool from BlockPct until the window resets.
const (
	WarnPct  = 80
	BlockPct = 90
)

// SourceServer is the source of the server's readings on a satellite.
const SourceServer = "server"

// Plausibility bounds: a reading is stored only if it is not from the
// future (beyond MaxFutureSkew of clock drift), and no window resets later
// than its own length after the reading (plus resetSlack), never more than
// MaxResetAhead after it. A forged or broken reading can therefore hold a
// tool back for one window at most, and the owner can clear it.
const (
	MaxFutureSkew = 5 * time.Minute
	MaxResetAhead = 8 * 24 * time.Hour
	resetSlack    = 10 * time.Minute
	maxWindowMin  = 14 * 24 * 60
)

// ErrImplausible marks a reading Record refuses (taken in the future, or a
// window longer than two weeks). Callers skip it; it is not a failure of
// the ingest.
var ErrImplausible = errors.New("plan limits: implausible reading")

// Window is one rate-limit window.
type Window struct {
	Name      string  `json:"name"`
	UsedPct   float64 `json:"used_pct"`
	WindowMin int     `json:"window_min,omitempty"`
	ResetsAt  int64   `json:"resets_at,omitempty"` // Unix seconds, 0 = unknown
}

// Reading is the latest state of one tool's limits from one source.
type Reading struct {
	Tool string `json:"tool"`
	// Source is "" for this machine, a device id (server role) or
	// SourceServer (satellite role). It is never sent over the wire as is:
	// the receiver sets it.
	Source  string   `json:"source,omitempty"`
	LimitID string   `json:"limit_id,omitempty"`
	Via     string   `json:"via"`
	At      int64    `json:"at"` // Unix seconds of the reading
	Windows []Window `json:"windows"`
}

// Valid reports whether r can be stored.
func (r Reading) Valid() bool {
	if (r.Tool != ToolClaude && r.Tool != ToolCodex) || r.At <= 0 || len(r.LimitID) > 64 || len(r.Windows) > 8 {
		return false
	}
	for _, w := range r.Windows {
		if w.Name == "" || len(w.Name) > 32 || w.UsedPct < 0 || w.UsedPct > 1000 || w.ResetsAt < 0 {
			return false
		}
	}
	return true
}

// Execer is a *sql.DB, *sql.Tx or *state.DB.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// Querier is a *sql.DB, *sql.Tx or *state.DB.
type Querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// Sanitize checks r against now: a reading from the future or with a
// window over two weeks is refused (ErrImplausible); a reset time beyond
// the window's length after the reading (or beyond MaxResetAhead) is cut
// back to that bound.
func Sanitize(r Reading, now time.Time) (Reading, error) {
	if !r.Valid() {
		return r, fmt.Errorf("%w: invalid reading of %q", ErrImplausible, r.Tool)
	}
	if r.At > now.Add(MaxFutureSkew).Unix() {
		return r, fmt.Errorf("%w: %s reading taken %s in the future", ErrImplausible, r.Tool, time.Unix(r.At, 0).Sub(now).Round(time.Second))
	}
	ws := make([]Window, 0, len(r.Windows))
	for _, w := range r.Windows {
		if w.WindowMin < 0 || w.WindowMin > maxWindowMin {
			return r, fmt.Errorf("%w: %s window of %d minutes", ErrImplausible, r.Tool, w.WindowMin)
		}
		if w.ResetsAt > 0 {
			limit := r.At + int64(MaxResetAhead/time.Second)
			if w.WindowMin > 0 {
				if l := r.At + int64(w.WindowMin)*60 + int64(resetSlack/time.Second); l < limit {
					limit = l
				}
			}
			if w.ResetsAt > limit {
				w.ResetsAt = limit
			}
		}
		ws = append(ws, w)
	}
	r.Windows = ws
	return r, nil
}

// Record stores r, sanitized against now, unless a newer reading of the
// same tool, source and limit id is stored already. An implausible reading
// returns an error wrapping ErrImplausible and stores nothing.
func Record(x Execer, r Reading, now time.Time) error {
	r, err := Sanitize(r, now)
	if err != nil {
		return err
	}
	ws := r.Windows
	if ws == nil {
		ws = []Window{}
	}
	b, err := json.Marshal(ws)
	if err != nil {
		return fmt.Errorf("plan limits: %w", err)
	}
	_, err = x.Exec(`INSERT INTO plan_limits (tool, source, limit_id, ts, via, windows) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(tool, source, limit_id) DO UPDATE SET ts = excluded.ts, via = excluded.via, windows = excluded.windows
		WHERE excluded.ts >= plan_limits.ts`, r.Tool, r.Source, r.LimitID, r.At, r.Via, string(b))
	if err != nil {
		return fmt.Errorf("plan limits: %w", err)
	}
	return nil
}

// List returns every stored reading, by tool, then source, then limit id.
func List(q Querier) ([]Reading, error) {
	return list(q, `SELECT tool, source, limit_id, ts, via, windows FROM plan_limits ORDER BY tool, source, limit_id`)
}

// Local returns this machine's own readings (source "").
func Local(q Querier) ([]Reading, error) {
	return list(q, `SELECT tool, source, limit_id, ts, via, windows FROM plan_limits WHERE source = '' ORDER BY tool, limit_id`)
}

func list(q Querier, query string) ([]Reading, error) {
	rows, err := q.Query(query)
	if err != nil {
		return nil, fmt.Errorf("plan limits: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Reading
	for rows.Next() {
		var r Reading
		var ws string
		if err := rows.Scan(&r.Tool, &r.Source, &r.LimitID, &r.At, &r.Via, &ws); err != nil {
			return nil, fmt.Errorf("plan limits: %w", err)
		}
		if json.Unmarshal([]byte(ws), &r.Windows) != nil {
			r.Windows = nil
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Wait is a tool that must not start a new run before Until.
type Wait struct {
	Tool    string    `json:"tool"`
	Source  string    `json:"source"`
	Window  string    `json:"window"`
	UsedPct float64   `json:"used_pct"`
	Until   time.Time `json:"until"`
}

// Text describes w for the dispatch status, e.g. "claude waits for the
// plan limit: five_hour window at 92% until 14:30".
func (w Wait) Text() string {
	return fmt.Sprintf("%s waits for the plan limit: %s window at %.0f%% until %s",
		w.Tool, windowLabel(w.Window), w.UsedPct, w.Until.Local().Format("Mon 15:04"))
}

func windowLabel(name string) string {
	switch name {
	case WindowFiveHour:
		return "5-hour"
	case WindowWeekly:
		return "weekly"
	}
	return name
}

// Waits returns, per tool, the window that blocks it longest: any reading
// (from any source: one subscription serves the VM and the Mac) with a
// window at BlockPct or more that has not reset yet at now.
func Waits(q Querier, now time.Time) ([]Wait, error) {
	all, err := List(q)
	if err != nil {
		return nil, err
	}
	byTool := map[string]Wait{}
	for _, r := range all {
		for _, w := range r.Windows {
			// A reset beyond the plausibility bound (a row stored before the
			// bound existed) holds nothing back.
			if w.UsedPct < BlockPct || w.ResetsAt <= now.Unix() || w.ResetsAt > now.Add(MaxResetAhead+MaxFutureSkew).Unix() {
				continue
			}
			until := time.Unix(w.ResetsAt, 0)
			if cur, ok := byTool[r.Tool]; !ok || until.After(cur.Until) {
				byTool[r.Tool] = Wait{Tool: r.Tool, Source: r.Source, Window: w.Name, UsedPct: w.UsedPct, Until: until}
			}
		}
	}
	out := make([]Wait, 0, len(byTool))
	for _, w := range byTool {
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Tool < out[j].Tool })
	return out, nil
}

// Blocked returns the wait of tool at now, if any. An unreadable table
// blocks nothing: the daily budget still bounds the spend, and the plan
// itself refuses work past its limit.
func Blocked(q Querier, tool string, now time.Time) (Wait, bool) {
	ws, err := Waits(q, now)
	if err != nil {
		return Wait{}, false
	}
	for _, w := range ws {
		if w.Tool == tool {
			return w, true
		}
	}
	return Wait{}, false
}

// Delete removes one stored reading (the owner's "Clear" in the Costs view).
// It reports whether a reading was there.
func Delete(x Execer, tool, source, limitID string) (bool, error) {
	res, err := x.Exec(`DELETE FROM plan_limits WHERE tool = ? AND source = ? AND limit_id = ?`, tool, source, limitID)
	if err != nil {
		return false, fmt.Errorf("plan limits: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("plan limits: %w", err)
	}
	return n > 0, nil
}
