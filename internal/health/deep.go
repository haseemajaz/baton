package health

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Alert names of the deep checks (what `baton health` can see inside Baton:
// the runner, the dispatcher, the Telegram poller, runs and Forgejo syncs).
const (
	KeyRunner     = "runner"
	KeyDispatcher = "dispatcher"
	KeyTelegram   = "telegram-poller"
	KeyOverdue    = "runs-overdue"
	KeyForgejo    = "forgejo-sync"
)

// Deep are the limits of the deep checks; a zero limit turns its check off.
type Deep struct {
	// Runner: the runner's unix socket must answer an alive request.
	Runner bool
	// DispatcherStale: the last dispatcher tick is older than this.
	DispatcherStale time.Duration
	// TelegramStale: the Telegram poller has not reported for this long.
	TelegramStale time.Duration
	// RunOverdue: a run still "running" this long past its own deadline.
	RunOverdue time.Duration
	// SyncLag: the last fully successful Forgejo sync round is older than this.
	SyncLag time.Duration
	// PushFailures: this many Forgejo rounds in a row failed.
	PushFailures int
}

// DeepDeps are what the deep checks read from Baton's own state; nil
// functions skip their check.
type DeepDeps struct {
	// RunnerAlive asks the runner socket; nil error = it answers.
	RunnerAlive func(ctx context.Context) error
	// DispatchTick is when the dispatcher last ran its tick.
	DispatchTick func() (t time.Time, found bool)
	// TelegramPoll is the poller's last reported state and when.
	TelegramPoll func() (state string, at time.Time, found bool)
	// OverdueRuns lists the ids of runs running past their deadline plus grace.
	OverdueRuns func(now time.Time, grace time.Duration) ([]string, error)
	// ForgejoSync is the last fully successful sync round and how many rounds
	// in a row have failed since.
	ForgejoSync func() (okAt time.Time, failures int, found bool)
}

// deep runs the checks that need Baton to be up. Each examined key is added to
// Checked, so a recovered problem is cleared.
func deep(ctx context.Context, lim Deep, dd DeepDeps, now time.Time, r *Result) {
	problem := func(key, msg string) { r.Problems = append(r.Problems, Finding{key, msg}) }
	if lim.Runner && dd.RunnerAlive != nil {
		r.Checked = append(r.Checked, KeyRunner)
		if err := dd.RunnerAlive(ctx); err != nil {
			problem(KeyRunner, fmt.Sprintf("the agent runner does not answer on its socket (%v)", err))
		}
	}
	if lim.DispatcherStale > 0 && dd.DispatchTick != nil {
		r.Checked = append(r.Checked, KeyDispatcher)
		if t, ok := dd.DispatchTick(); ok && now.Sub(t) > lim.DispatcherStale {
			problem(KeyDispatcher, fmt.Sprintf("the dispatcher has not ticked for %d minutes (limit %d)", int(now.Sub(t).Minutes()), int(lim.DispatcherStale.Minutes())))
		}
	}
	if lim.TelegramStale > 0 && dd.TelegramPoll != nil {
		r.Checked = append(r.Checked, KeyTelegram)
		if st, at, ok := dd.TelegramPoll(); ok && st != "not running" {
			// The poller refreshes its state at least every 5 minutes while it runs.
			if age := now.Sub(at); age > lim.TelegramStale {
				problem(KeyTelegram, fmt.Sprintf("the Telegram poller has not reported for %d minutes (last: %s)", int(age.Minutes()), oneLine(st)))
			}
		}
	}
	if lim.RunOverdue > 0 && dd.OverdueRuns != nil {
		r.Checked = append(r.Checked, KeyOverdue)
		ids, err := dd.OverdueRuns(now, lim.RunOverdue)
		switch {
		case err != nil:
			problem(KeyOverdue, fmt.Sprintf("running runs cannot be read (%v)", err))
		case len(ids) > 0:
			problem(KeyOverdue, fmt.Sprintf("%d run(s) running more than %d minutes past their deadline: %s", len(ids), int(lim.RunOverdue.Minutes()), strings.Join(first(ids, 3), ", ")))
		}
	}
	if (lim.SyncLag > 0 || lim.PushFailures > 0) && dd.ForgejoSync != nil {
		r.Checked = append(r.Checked, KeyForgejo)
		okAt, fails, found := dd.ForgejoSync()
		switch {
		case !found:
		case lim.PushFailures > 0 && fails >= lim.PushFailures:
			problem(KeyForgejo, fmt.Sprintf("the Forgejo sync or push failed %d rounds in a row (last success %s ago)", fails, since(now, okAt)))
		case lim.SyncLag > 0 && !okAt.IsZero() && now.Sub(okAt) > lim.SyncLag:
			problem(KeyForgejo, fmt.Sprintf("no successful Forgejo sync for %s (limit %d minutes)", since(now, okAt), int(lim.SyncLag.Minutes())))
		}
	}
}

func first(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func since(now, t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return fmt.Sprintf("%d minutes", int(now.Sub(t).Minutes()))
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}
