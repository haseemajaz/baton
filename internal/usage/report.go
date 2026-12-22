package usage

import (
	"fmt"
	"sort"
	"time"

	"baton/internal/config"
	"baton/internal/state"
)

// Unassigned is the project key for usage outside every root.
const Unassigned = "(unassigned)"

// Row is one group of a cost summary. CacheWrite is 5m+1h writes. Unpriced
// counts the tokens (all kinds) of models without a known price; their USD
// is not included.
type Row struct {
	Key                                  string
	Input, Output, CacheWrite, CacheRead int64
	USD                                  float64
	Unpriced                             int64
	Sessions                             int
}

// SessionCost is one session's cost. Context is input+cache_read+cache_write
// per turn; Model and Project are the ones with the most turns (a session
// can move between projects).
type SessionCost struct {
	Tool, Session, Project, Model string
	USD                           float64
	Turns                         int
	AvgContext                    int64
	MaxContext                    int64
}

var groupExpr = map[string]string{
	"project": "project_id",
	"model":   "model",
	"tool":    "tool",
	"day":     "date(ts, 'unixepoch', 'localtime')",
}

// Summarize groups usage since the given time by project, model, tool or
// day, priced with the table at config.PricesPath().
func Summarize(db *state.DB, since time.Time, by string) ([]Row, error) {
	p, err := LoadPrices(config.PricesPath())
	if err != nil {
		return nil, err
	}
	return SummarizeWith(db, since, by, p)
}

// SummarizeWith is Summarize with an explicit price table.
func SummarizeWith(db *state.DB, since time.Time, by string, p Prices) ([]Row, error) {
	expr, ok := groupExpr[by]
	if !ok {
		return nil, fmt.Errorf("unknown grouping %q (want project, model, tool or day)", by)
	}
	q := `SELECT ` + expr + `, model, sum(input), sum(output), sum(cache_write5m), sum(cache_write1h), sum(cache_read),
		sum(reported_usd), reported_usd > 0 FROM usage WHERE ts >= ? GROUP BY 1, 2, reported_usd > 0`
	rows, err := db.Query(q, since.Unix())
	if err != nil {
		return nil, fmt.Errorf("summarize: %w", err)
	}
	defer func() { _ = rows.Close() }()
	agg := map[string]*Row{}
	for rows.Next() {
		var key, model string
		var in, out, w5, w1, rd int64
		var reported float64
		var hasReported bool
		if err := rows.Scan(&key, &model, &in, &out, &w5, &w1, &rd, &reported, &hasReported); err != nil {
			return nil, fmt.Errorf("summarize scan: %w", err)
		}
		r := agg[key]
		if r == nil {
			r = &Row{Key: key}
			agg[key] = r
		}
		r.Input += in
		r.Output += out
		r.CacheWrite += w5 + w1
		r.CacheRead += rd
		if hasReported {
			r.USD += reported // the engine's own figure (OpenCode, OpenRouter)
		} else if pr, ok := p.Lookup(model); ok && pr.Known {
			r.USD += pr.cost(in, out, w5, w1, rd)
		} else {
			r.Unpriced += in + out + w5 + w1 + rd
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := countSessions(db, expr, since, agg); err != nil {
		return nil, err
	}
	out := make([]Row, 0, len(agg))
	for _, r := range agg {
		out = append(out, *r)
	}
	for i := range out {
		out[i].Key = displayKey(by, out[i].Key)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if by == "day" {
			return a.Key < b.Key
		}
		if a.USD != b.USD {
			return a.USD > b.USD
		}
		if ta, tb := a.tokens(), b.tokens(); ta != tb {
			return ta > tb
		}
		return a.Key < b.Key
	})
	return out, nil
}

func (r Row) tokens() int64 { return r.Input + r.Output + r.CacheWrite + r.CacheRead }

func displayKey(by, k string) string {
	if k != "" {
		return k
	}
	if by == "project" {
		return Unassigned
	}
	return "(unknown)"
}

func countSessions(db *state.DB, expr string, since time.Time, agg map[string]*Row) error {
	rows, err := db.Query(`SELECT `+expr+`, count(DISTINCT tool || char(0) || session) FROM usage WHERE ts >= ? GROUP BY 1`, since.Unix())
	if err != nil {
		return fmt.Errorf("count sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var key string
		var n int
		if err := rows.Scan(&key, &n); err != nil {
			return err
		}
		if r := agg[key]; r != nil {
			r.Sessions = n
		}
	}
	return rows.Err()
}

// TopSessions returns the n most expensive sessions with usage since the given
// time, priced with the table at config.PricesPath().
func TopSessions(db *state.DB, since time.Time, n int) ([]SessionCost, error) {
	p, err := LoadPrices(config.PricesPath())
	if err != nil {
		return nil, err
	}
	return TopSessionsWith(db, since, n, p)
}

// TopSessionsWith is TopSessions with an explicit price table. Ties (e.g.
// unpriced Codex sessions) are ordered by maximum context.
func TopSessionsWith(db *state.DB, since time.Time, n int, p Prices) ([]SessionCost, error) {
	rows, err := db.Query(`SELECT tool, session, project_id, model, count(*),
			sum(input), sum(output), sum(cache_write5m), sum(cache_write1h), sum(cache_read),
			max(input + cache_read + cache_write5m + cache_write1h), sum(reported_usd), reported_usd > 0
		FROM usage WHERE ts >= ? GROUP BY tool, session, project_id, model, reported_usd > 0`, since.Unix())
	if err != nil {
		return nil, fmt.Errorf("top sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type acc struct {
		SessionCost
		ctxSum     int64
		modelTurns map[string]int
		projTurns  map[string]int
	}
	m := map[[2]string]*acc{}
	for rows.Next() {
		var tool, sess, proj, model string
		var turns int
		var in, out, w5, w1, rd, maxCtx int64
		var reported float64
		var hasReported bool
		if err := rows.Scan(&tool, &sess, &proj, &model, &turns, &in, &out, &w5, &w1, &rd, &maxCtx, &reported, &hasReported); err != nil {
			return nil, fmt.Errorf("top sessions scan: %w", err)
		}
		k := [2]string{tool, sess}
		a := m[k]
		if a == nil {
			a = &acc{SessionCost: SessionCost{Tool: tool, Session: sess}, modelTurns: map[string]int{}, projTurns: map[string]int{}}
			m[k] = a
		}
		a.modelTurns[model] += turns
		a.projTurns[proj] += turns
		a.Turns += turns
		a.ctxSum += in + rd + w5 + w1
		a.MaxContext = max(a.MaxContext, maxCtx)
		if hasReported {
			a.USD += reported
		} else if pr, ok := p.Lookup(model); ok && pr.Known {
			a.USD += pr.cost(in, out, w5, w1, rd)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]SessionCost, 0, len(m))
	for _, a := range m {
		if a.Turns > 0 {
			a.AvgContext = a.ctxSum / int64(a.Turns)
		}
		a.Model, a.Project = mostTurns(a.modelTurns), mostTurns(a.projTurns)
		if a.Project == "" {
			a.Project = Unassigned
		}
		out = append(out, a.SessionCost)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.USD != b.USD {
			return a.USD > b.USD
		}
		if a.MaxContext != b.MaxContext {
			return a.MaxContext > b.MaxContext
		}
		return a.Session < b.Session
	})
	if n > 0 && len(out) > n {
		out = out[:n]
	}
	return out, nil
}

// mostTurns returns the key with the highest count (ties: smallest key).
func mostTurns(m map[string]int) string {
	best, n := "", -1
	for _, k := range sortedKeys(m) {
		if m[k] > n {
			best, n = k, m[k]
		}
	}
	return best
}

// SessionUSD is the API-equivalent USD of the usage rows of one session of
// tool, and how many rows it has (0: not ingested yet). Rows of models
// without a known price count as rows but add no USD.
func SessionUSD(db *state.DB, tool, session string, p Prices) (usd float64, rows int, err error) {
	rs, err := db.Query(`SELECT model, count(*), sum(input), sum(output), sum(cache_write5m), sum(cache_write1h), sum(cache_read),
		sum(reported_usd), reported_usd > 0 FROM usage WHERE tool = ? AND session = ? GROUP BY model, reported_usd > 0`, tool, session)
	if err != nil {
		return 0, 0, fmt.Errorf("session usage: %w", err)
	}
	defer func() { _ = rs.Close() }()
	for rs.Next() {
		var model string
		var n int
		var in, out, w5, w1, rd int64
		var reported float64
		var hasReported bool
		if err := rs.Scan(&model, &n, &in, &out, &w5, &w1, &rd, &reported, &hasReported); err != nil {
			return 0, 0, fmt.Errorf("session usage scan: %w", err)
		}
		rows += n
		if hasReported {
			usd += reported
		} else if pr, ok := p.Lookup(model); ok && pr.Known {
			usd += pr.cost(in, out, w5, w1, rd)
		}
	}
	return usd, rows, rs.Err()
}
