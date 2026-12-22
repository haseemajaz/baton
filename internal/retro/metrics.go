package retro

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"baton/internal/backlog"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/state"
	"baton/internal/usage"
)

// Metric names a proposal can be measured by. All of them are "lower is
// better".
const (
	MetricCostPerDone  = "cost_per_done"
	MetricOpusShare    = "opus_share"
	MetricAvgContext   = "avg_context"
	MetricGateFailRate = "gate_fail_rate"
	MetricCostWeek     = "cost_week"
)

// MetricNames lists every metric a proposal may name.
var MetricNames = []string{MetricCostPerDone, MetricOpusShare, MetricAvgContext, MetricGateFailRate, MetricCostWeek}

// IsMetric reports whether name is a known metric.
func IsMetric(name string) bool { return slices.Contains(MetricNames, name) }

// WeekMetrics are the numbers of one 7-day window [From, To).
//
// CostUSD is the API-equivalent cost of priced models. OpusShare is the share
// of all tokens (input, output, cache write and read) used by top-tier models
// (ID containing "opus" or "fable"). CacheReadRatio is cache reads over all
// input-side tokens. AvgContext is input-side tokens per turn. Done counts
// item_moved events into Done, Created counts item_added events (answered
// decisions are not counted as done work). GateFailRate is failed / run
// (skipped runs excluded).
//
// BrainContextShare is the share of agent sessions last seen in the window
// that called brain_context; BrainWritesPerDone is note writes by sessions
// (origin "session", not baton's own) in the window per done item (0 without
// done items). Both are higher-is-better and informational: they are not
// proposal metrics.
type WeekMetrics struct {
	Week                       string // "YYYY-MM-DD..YYYY-MM-DD", last day inclusive
	From, To                   time.Time
	CostUSD, CostPerDone       float64
	Done, Created              int
	OpusShare, CacheReadRatio  float64
	AvgContext                 int64
	Turns, GateRuns, GateFails int
	GateFailRate               float64
	BrainContextShare          float64
	BrainWritesPerDone         float64
}

// Metrics are the current week's numbers plus the four weeks before it.
// AgedDecisions counts open decisions (Needs decision, no Decision note) in
// tracked projects and in baton's own repo whose item_added event is older
// than 7 days; the file has no dates, so items without such an event count as
// not aged. GateFailures is failures per check name in the current week.
type Metrics struct {
	WeekMetrics
	AgedDecisions int
	GateFailures  map[string]int
	Prev          []WeekMetrics
}

// Value returns the named metric.
func (w WeekMetrics) Value(name string) (float64, bool) {
	switch name {
	case MetricCostPerDone:
		return w.CostPerDone, true
	case MetricOpusShare:
		return w.OpusShare, true
	case MetricAvgContext:
		return float64(w.AvgContext), true
	case MetricGateFailRate:
		return w.GateFailRate, true
	case MetricCostWeek:
		return w.CostUSD, true
	}
	return 0, false
}

// Compute returns the metrics of the 7 days ending at now and of the four
// 7-day windows before. AgedDecisions additionally reads the BACKLOG.md of
// tracked projects; batonRepo (may be "") is always included.
func Compute(db *state.DB, prices usage.Prices, now time.Time, batonRepo string) (Metrics, error) {
	var m Metrics
	for i := range 5 {
		to := now.AddDate(0, 0, -7*i)
		w, err := week(db, prices, to.AddDate(0, 0, -7), to)
		if err != nil {
			return m, err
		}
		if i == 0 {
			m.WeekMetrics = w
		} else {
			m.Prev = append(m.Prev, w)
		}
	}
	var err error
	if m.GateFailures, err = gateFailures(db, m.From, m.To); err != nil {
		return m, err
	}
	m.AgedDecisions, err = agedDecisions(db, now, batonRepo)
	return m, err
}

func week(db *state.DB, prices usage.Prices, from, to time.Time) (WeekMetrics, error) {
	w := WeekMetrics{From: from, To: to,
		Week: from.Format(time.DateOnly) + ".." + to.Add(-time.Second).Format(time.DateOnly)}
	rows, err := db.Query(`SELECT model, count(*), sum(input), sum(output), sum(cache_write5m), sum(cache_write1h), sum(cache_read)
		FROM usage WHERE ts >= ? AND ts < ? GROUP BY model`, from.Unix(), to.Unix())
	if err != nil {
		return w, fmt.Errorf("retro usage: %w", err)
	}
	var all, top, inSide, read int64
	for rows.Next() {
		var r usage.Record
		var n int
		if err := rows.Scan(&r.Model, &n, &r.Input, &r.Output, &r.CacheWrite5m, &r.CacheWrite1h, &r.CacheRead); err != nil {
			_ = rows.Close()
			return w, fmt.Errorf("retro usage scan: %w", err)
		}
		if usd, ok := usage.Cost(r, prices); ok {
			w.CostUSD += usd
		}
		in := r.Input + r.CacheWrite5m + r.CacheWrite1h + r.CacheRead
		tok := in + r.Output
		all += tok
		inSide += in
		read += r.CacheRead
		w.Turns += n
		if m := strings.ToLower(r.Model); strings.Contains(m, "opus") || strings.Contains(m, "fable") {
			top += tok
		}
	}
	if err := rows.Close(); err != nil {
		return w, err
	}
	if err := rows.Err(); err != nil {
		return w, err
	}
	if all > 0 {
		w.OpusShare = float64(top) / float64(all)
	}
	if inSide > 0 {
		w.CacheReadRatio = float64(read) / float64(inSide)
	}
	if w.Turns > 0 {
		w.AvgContext = inSide / int64(w.Turns)
	}
	err = db.QueryRow(`SELECT
			coalesce(sum(CASE WHEN kind = 'item_moved' AND text LIKE '%-> Done' THEN 1 ELSE 0 END), 0),
			coalesce(sum(CASE WHEN kind = 'item_added' THEN 1 ELSE 0 END), 0)
		FROM events WHERE ts >= ? AND ts < ?`, from.Unix(), to.Unix()).Scan(&w.Done, &w.Created)
	if err != nil {
		return w, fmt.Errorf("retro events: %w", err)
	}
	if w.Done > 0 {
		w.CostPerDone = w.CostUSD / float64(w.Done)
	}
	err = db.QueryRow(`SELECT count(*), coalesce(sum(CASE WHEN ok = 0 THEN 1 ELSE 0 END), 0)
		FROM gate_runs WHERE skipped = 0 AND ts >= ? AND ts < ?`, from.Unix(), to.Unix()).Scan(&w.GateRuns, &w.GateFails)
	if err != nil {
		return w, fmt.Errorf("retro gate runs: %w", err)
	}
	if w.GateRuns > 0 {
		w.GateFailRate = float64(w.GateFails) / float64(w.GateRuns)
	}
	return w, brainMetrics(db, &w)
}

func brainMetrics(db *state.DB, w *WeekMetrics) error {
	var sessions, withContext, writes int
	err := db.QueryRow(`SELECT count(*), coalesce(sum(EXISTS (SELECT 1 FROM brain_events b
			WHERE b.tool = s.tool AND b.session = s.session AND b.op = 'context')), 0)
		FROM agent_sessions s WHERE s.last_seen >= ? AND s.last_seen < ?`, w.From.UnixMilli(), w.To.UnixMilli()).Scan(&sessions, &withContext)
	if err != nil {
		return fmt.Errorf("retro brain sessions: %w", err)
	}
	if sessions > 0 {
		w.BrainContextShare = float64(withContext) / float64(sessions)
	}
	err = db.QueryRow(`SELECT count(*) FROM brain_events WHERE op = 'write' AND origin = 'session' AND ts >= ? AND ts < ?`,
		w.From.UnixMilli(), w.To.UnixMilli()).Scan(&writes)
	if err != nil {
		return fmt.Errorf("retro brain writes: %w", err)
	}
	if w.Done > 0 {
		w.BrainWritesPerDone = float64(writes) / float64(w.Done)
	}
	return nil
}

func gateFailures(db *state.DB, from, to time.Time) (map[string]int, error) {
	rows, err := db.Query(`SELECT check_name, count(*) FROM gate_runs
		WHERE ok = 0 AND skipped = 0 AND ts >= ? AND ts < ? GROUP BY check_name`, from.Unix(), to.Unix())
	if err != nil {
		return nil, fmt.Errorf("retro gate failures: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err != nil {
			return nil, err
		}
		out[name] = n
	}
	return out, rows.Err()
}

func agedDecisions(db *state.DB, now time.Time, batonRepo string) (int, error) {
	tracked := projects.TrackTracked
	ps, err := projects.List(db, projects.Filter{Track: &tracked})
	if err != nil {
		return 0, err
	}
	if batonRepo != "" && !slices.ContainsFunc(ps, func(p projects.Project) bool { return samePath(p.Path, batonRepo) }) {
		ps = append(ps, batonProject(db, batonRepo))
	}
	evs, err := events.List(db, time.Time{}, 0)
	if err != nil {
		return 0, err
	}
	cutoff := now.AddDate(0, 0, -7)
	old := map[string]bool{} // project_id + " " + item ID
	for _, e := range evs {
		if e.Kind != "item_added" || !e.TS.Before(cutoff) {
			continue
		}
		if id, _, ok := strings.Cut(e.Text, " "); ok {
			old[e.ProjectID+" "+id] = true
		}
	}
	n := 0
	for _, p := range ps {
		doc, err := backlog.OpenStore(p.Path).Load()
		if err != nil {
			continue // unreadable backlogs are reported elsewhere
		}
		for _, it := range doc.Items() {
			if it.Status != backlog.NeedsDecision || hasNote(*it, backlog.KeyDecision) {
				continue
			}
			if old[p.ID+" "+it.ID] {
				n++
			}
		}
	}
	return n, nil
}

func hasNote(it backlog.Item, key string) bool {
	return slices.ContainsFunc(it.Notes, func(n backlog.Note) bool { return n.Key == key })
}

func note(it backlog.Item, key string) string {
	for _, n := range it.Notes {
		if n.Key == key {
			return n.Text
		}
	}
	return ""
}

// bodyValue returns the text after "Key:" in the first matching body line.
func bodyValue(it backlog.Item, key string) string {
	for _, l := range it.Body {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), ":"); ok && strings.EqualFold(strings.TrimSpace(k), key) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// metricOf returns the metric named in the item's "Metric:" body line.
func metricOf(it backlog.Item) string {
	f := strings.Fields(strings.ToLower(bodyValue(it, "Metric")))
	if len(f) == 0 {
		return ""
	}
	name := strings.Trim(f[0], "`.,;:()")
	if IsMetric(name) {
		return name
	}
	return ""
}
