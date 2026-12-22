package dispatch

import (
	"fmt"
	"log/slog"
	"strings"
	"time"

	"baton/internal/planlimits"
	"baton/internal/spending"
	"baton/internal/state"
)

// budgetBlocks returns why c may not start now ("" = it may): the plan limit of its tool, the Codex
// runs per day, the pooled daily budget, the project's daily budget and the monthly budget, with the
// effective spending limits. A spend query that fails fails closed (nothing starts, the reason says
// so) instead of reading a busy database as $0 spent. Days and months are counted in the budget
// zone (spending.Location) on every host.
func (d *Dispatcher) budgetBlocks(c Candidate, now time.Time) string {
	if w, ok := planlimits.Blocked(d.DB, c.Tool, now); ok {
		return w.Text()
	}
	lim := Limits(d.DB, d.Cfg)
	loc := spending.Location(d.DB, d.Cfg)
	now = now.In(loc)
	spent, codexRuns, err := SpentTodayErr(d.DB, now)
	if err != nil {
		return unavailable(err)
	}
	if d.External != nil {
		usd, runs := d.External(spending.DayOf(now, loc))
		spent, codexRuns = spent+usd, codexRuns+runs
	}
	if c.Tool == ToolCodex {
		if codexRuns >= lim.CodexRunsPerDay {
			return "codex limit reached"
		}
		return ""
	}
	reserved, err := ReservedUSDErr(d.DB)
	if err != nil {
		return unavailable(err)
	}
	cp := d.runCap(lim, c)
	if spent+reserved+cp > lim.DailyUSD {
		return ReasonBudget
	}
	if pcap := lim.ProjectDaily(c.ProjectID); pcap > 0 {
		ps, pr, err := SpentTodayProject(d.DB, now, c.ProjectID)
		if err != nil {
			return unavailable(err)
		}
		if ps+pr+cp > pcap {
			return fmt.Sprintf("%s ($%.2f of $%.2f today)", ReasonProjectBudget, ps+pr, pcap)
		}
	}
	if lim.MonthlyUSD > 0 {
		ms, err := d.monthSpentErr(now)
		if err != nil {
			return unavailable(err)
		}
		if ms+reserved+cp > lim.MonthlyUSD {
			return ReasonMonthly
		}
	}
	return ""
}

func unavailable(err error) string {
	slog.Error("dispatch: spend unreadable, not starting runs", "err", err)
	return ReasonBudgetUnavailable + ": " + oneLine(err.Error(), 120)
}

// monthSpentErr is the pooled spend this month (the other side's reserved caps included, as for the day).
func (d *Dispatcher) monthSpentErr(now time.Time) (float64, error) {
	loc := spending.Location(d.DB, d.Cfg)
	usd, err := SpentMonthErr(d.DB, now, loc)
	if err != nil {
		return 0, err
	}
	if d.ExternalMonth != nil {
		usd += d.ExternalMonth(spending.MonthOf(now, loc), spending.DayOf(now, loc))
	}
	return usd, nil
}

func monthSpent(db *state.DB, now time.Time, loc *time.Location, external func(month, day string) float64) float64 {
	usd := SpentMonth(db, now, loc)
	if external != nil {
		usd += external(spending.MonthOf(now, loc), spending.DayOf(now, loc))
	}
	return usd
}

// Thresholds are the shares of a budget at which the owner is told (once per period).
var Thresholds = []int{50, 80, 100}

// watchBudget sends the budget alerts: at 50, 80 and 100 percent of the daily and the monthly budget,
// each once per day or month (budget_alerts). Spend is what was spent (reservations do not count). A
// failing query sends nothing (the next tick tries again), and an alert counts as sent only once it was.
func (d *Dispatcher) watchBudget(now time.Time) {
	if d.Notify == nil {
		return
	}
	lim := Limits(d.DB, d.Cfg)
	loc := spending.Location(d.DB, d.Cfg)
	now = now.In(loc)
	day := spending.DayOf(now, loc)
	spent, _, err := SpentTodayErr(d.DB, now)
	if err != nil {
		return
	}
	if d.External != nil {
		usd, _ := d.External(day)
		spent += usd
	}
	d.alertThresholds("day", day, "daily budget", spent, lim.DailyUSD, now)
	if lim.MonthlyUSD > 0 {
		if ms, err := d.monthSpentErr(now); err == nil {
			d.alertThresholds("month", spending.MonthOf(now, loc), "monthly budget", ms, lim.MonthlyUSD, now)
		}
	}
	_, _ = d.DB.Exec(`DELETE FROM budget_alerts WHERE at < ?`, now.AddDate(0, 0, -120).Unix())
}

func (d *Dispatcher) alertThresholds(scope, period, what string, spent, limit float64, now time.Time) {
	if limit <= 0 {
		return
	}
	pct := spent / limit * 100
	for _, th := range Thresholds {
		if pct < float64(th) {
			continue
		}
		d.alertOnce(scope, period, th, now, "Baton budget "+fmt.Sprint(th)+"%",
			fmt.Sprintf("%s %d%% used: $%.2f of $%.2f (%s).", capitalise(what), th, spent, limit, period))
	}
}

// notifyRetryEvery is the wait after a budget alert that could not be sent (a send may take seconds,
// and the dispatcher waits for it).
const notifyRetryEvery = 5 * time.Minute

// alertOnce sends a budget alert that was not sent yet for its scope, period and threshold, and
// records it only after the send worked: a failed one is tried again by a later tick (d.mu held).
func (d *Dispatcher) alertOnce(scope, period string, threshold int, now time.Time, title, body string) {
	if now.Before(d.notifyAfter) {
		return
	}
	var n int
	if err := d.DB.QueryRow(`SELECT COUNT(*) FROM budget_alerts WHERE scope = ? AND period = ? AND threshold = ?`, scope, period, threshold).Scan(&n); err != nil {
		slog.Warn("dispatch: budget alerts unreadable", "err", err)
		return
	}
	if n > 0 {
		return
	}
	if err := d.Notify(title, body); err != nil {
		slog.Warn("dispatch: budget alert not sent, trying again later", "err", err)
		d.notifyAfter = now.Add(notifyRetryEvery)
		return
	}
	if _, err := d.DB.Exec(`INSERT OR IGNORE INTO budget_alerts (scope, period, threshold, at) VALUES (?, ?, ?, ?)`, scope, period, threshold, now.Unix()); err != nil {
		slog.Warn("dispatch: budget alert not recorded", "err", err)
		d.notifyAfter = now.Add(notifyRetryEvery) // sent, not recorded: it may repeat, but not every tick
	}
}

func capitalise(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// noteHalt tells the owner once per day (or month) that the budget has stopped a start: the dispatcher
// had something to run and the budget said no. why is the reason route returned.
func (d *Dispatcher) noteHalt(c Candidate, why string, now time.Time) {
	if d.Notify == nil {
		return
	}
	scope, text := "", ""
	loc := spending.Location(d.DB, d.Cfg)
	period := spending.DayOf(now, loc)
	switch {
	case strings.Contains(why, ReasonMonthly):
		scope, period, text = "halt:month", spending.MonthOf(now, loc), "the monthly budget is used up"
	case strings.Contains(why, ReasonProjectBudget):
		scope, text = "halt:project:"+c.ProjectID, "the daily budget of project "+c.Project+" is used up"
	case strings.Contains(why, ReasonBudgetUnavailable):
		scope, text = "halt:unavailable", "the spend could not be read (failing closed)"
	case strings.Contains(why, ReasonBudget):
		scope, text = "halt:day", "the daily budget is used up"
	default:
		return
	}
	d.alertOnce(scope, period, 0, now, "Baton stopped starting agents", "Dispatch is halted: "+text+" ("+period+"). "+why)
}
