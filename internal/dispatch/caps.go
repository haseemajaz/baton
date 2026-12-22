package dispatch

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"baton/internal/engines"
	"baton/internal/spending"
	"baton/internal/state"
)

// Adaptive run caps (T-71). The size caps are ceilings sized for the worst case; reserving them for
// every run made the per-project daily budget refuse work that costs a few cents. A run's cap is
// twice what runs of its size really cost (95th percentile), between capFloorUSD and the size's cap.
const (
	capFloorUSD   = 1.0
	capMinSamples = 5
	capWindow     = 60 * 24 * time.Hour
	capSamples    = 200 // the newest runs a percentile looks at
)

// completedStates are the states of runs that did their work: a failed run (perhaps stopped at its
// cap) says nothing about what a task costs.
var completedStates = []string{StateReview, StateMerged, StateDiscarded, StateSentBack}

// AdaptiveCap is the cap of a size's run in a project: twice the 95th percentile of the project's
// completed task runs of that size in the last 60 days, else of every project's, at least
// capFloorUSD and at most ceiling. Fewer than capMinSamples runs (or an unreadable table) leave the
// ceiling. Routine and review runs (R- items) do not count.
func AdaptiveCap(db *state.DB, projectID, size string, ceiling float64, now time.Time) float64 {
	if ceiling <= capFloorUSD {
		return ceiling
	}
	for _, scope := range []string{projectID, ""} {
		usd := completedCosts(db, scope, size, now)
		if len(usd) < capMinSamples {
			continue
		}
		c := math.Ceil(percentile95(usd)*2*100) / 100
		return math.Min(ceiling, math.Max(capFloorUSD, c))
	}
	return ceiling
}

func completedCosts(db *state.DB, projectID, size string, now time.Time) []float64 {
	q := `SELECT usd FROM runs WHERE size = ? AND usd > 0 AND started >= ? AND item_id NOT LIKE 'R-%'
		AND state IN (` + strings.TrimSuffix(strings.Repeat("?,", len(completedStates)), ",") + `)`
	args := []any{size, now.Add(-capWindow).Unix()}
	for _, s := range completedStates {
		args = append(args, s)
	}
	if projectID != "" {
		q += ` AND project_id = ?`
		args = append(args, projectID)
	}
	q += ` ORDER BY started DESC LIMIT ?`
	args = append(args, capSamples)
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []float64
	for rows.Next() {
		var v float64
		if rows.Scan(&v) == nil {
			out = append(out, v)
		}
	}
	return out
}

// percentile95 is the nearest-rank 95th percentile of a non-empty sample.
func percentile95(v []float64) float64 {
	s := slices.Clone(v)
	slices.Sort(s)
	i := int(math.Ceil(0.95*float64(len(s)))) - 1
	return s[max(0, i)]
}

// runCap is the cost cap of a run of c: none for Codex (its plan bounds it), a job's own cap, else
// the adaptive cap under the size's cap (or the size's cap when adaptive caps are off).
func (d *Dispatcher) runCap(lim spending.Limits, c Candidate) float64 {
	if c.Tool == ToolCodex {
		return 0
	}
	if c.cap > 0 {
		return c.cap
	}
	ceiling := lim.Cap(c.Size)
	if !d.Cfg.Dispatch.AdaptiveCaps || strings.HasPrefix(c.ItemID, RoutineItemPrefix) {
		return ceiling // a routine's report or plan run is no task run: task history does not size it
	}
	return AdaptiveCap(d.DB, c.ProjectID, c.Size, ceiling, d.now())
}

// capHitRe matches the error of an engine stopping a run at its cost cap: Claude's result subtype
// error_max_budget_usd, or Baton's cost watchdog (engines.ErrCostCap). Only the run's error is read,
// never the agent's own text.
var capHitRe = regexp.MustCompile(`\berror_max_budget_usd\b|\b` + regexp.QuoteMeta(engines.ErrCostCap.Error()) + `\b`)

// ReasonCapRetry ends the reason of a run stopped at an adaptive cap and retried at the size's cap.
const ReasonCapRetry = "stopped at its cost cap"

// retryAtSizeCap retries, once, a run its engine stopped at an adaptive cap below the size's cap:
// the history guessed low, so the retry gets the size's cap. False when that does not apply.
func (d *Dispatcher) retryAtSizeCap(r live, res RunResult, reason string) bool {
	if d.NoAutoRetry || r.RetryOf != "" || r.ctx == nil || r.ctx.Err() != nil || r.Tool == ToolCodex || res.Err == nil {
		return false
	}
	if !capHitRe.MatchString(res.Err.Error()) {
		return false
	}
	ceiling := Limits(d.DB, d.Cfg).Cap(r.Size)
	if r.CapUSD <= 0 || r.CapUSD >= ceiling-0.005 {
		return false
	}
	return d.retryNowWith(r, res, fmt.Sprintf("%s ($%.2f, from past runs)", ReasonCapRetry, r.CapUSD), retryPlan{kind: kindCapRetry, capUSD: ceiling})
}
