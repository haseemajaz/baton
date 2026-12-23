package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"baton/internal/backlog"
	"baton/internal/breaker"
	"baton/internal/events"
	"baton/internal/settings"
)

// Reasons shown in Status.Reason by the hardening of T-56.
const (
	// ReasonDrain: a deploy is draining the runs; nothing new starts.
	ReasonDrain = "draining (a deploy is waiting for the running runs)"
	// ReasonBreaker prefixes the global circuit breaker's reason.
	ReasonBreaker = "circuit breaker tripped"
	// ReasonBudgetUnavailable: a spend query failed, so no run starts (fail closed).
	ReasonBudgetUnavailable = "budget unavailable (spend could not be read)"
	// ReasonProjectBudget: the project's daily budget is used up.
	ReasonProjectBudget = "project daily budget reached"
)

// ErrDraining refuses a start while a deploy drains the runs.
var ErrDraining = errors.New("dispatch: draining for a deploy; no run starts until the deploy is over (baton drain off)")

// Draining reports whether new starts are stopped for a deploy (setting drain; the CLI `baton drain on`).
func (d *Dispatcher) Draining() bool { return settings.Bool(d.DB, settings.KeyDrain, false) }

// br is the circuit breaker; Breaker is created from the dispatcher's database and configuration
// when the caller set none (tests, `baton dispatch`).
func (d *Dispatcher) br() *breaker.Service {
	d.brOnce.Do(func() {
		if d.Breaker == nil {
			d.Breaker = &breaker.Service{DB: d.DB, Cfg: d.Cfg.Dispatch.Breaker, Now: d.Now, Report: d.Report, Resolve: d.Resolve}
		}
	})
	return d.Breaker
}

// BreakerService returns the dispatcher's breaker (for the web API and the CLI).
func (d *Dispatcher) BreakerService() *breaker.Service { return d.br() }

// BreakerStatus is the breaker's part of Status.
type BreakerStatus struct {
	Tripped   bool
	Reason    string
	At        time.Time
	NextProbe time.Time
	Skipped   []breaker.Skip
	// Waiting are the items put back to Ready after an infrastructure failure, with their retry time.
	Waiting map[string]time.Time
}

func (d *Dispatcher) breakerStatus(now time.Time) BreakerStatus {
	g := d.br().State()
	bs := BreakerStatus{Tripped: g.Tripped, Reason: g.Reason, Skipped: d.br().Skipped()}
	if g.Tripped {
		bs.At, bs.NextProbe = time.Unix(g.At, 0), time.Unix(g.NextProbe, 0)
	}
	bs.Waiting, _ = breaker.Waiting(d.DB, now)
	return bs
}

// automaticBlocked is why nothing may start on its own now ("" = free): the drain, the global
// breaker (after trying its probe when one is due). The owner's own Run ignores the breaker, not the drain.
func (d *Dispatcher) automaticBlocked(ctx context.Context) string {
	if d.Draining() {
		return ReasonDrain
	}
	if g := d.br().State(); g.Tripped {
		d.br().Probe(ctx, d.Probe)
		if g = d.br().State(); g.Tripped {
			return ReasonBreaker + ": " + g.Reason
		}
	}
	return ""
}

// countFailure tells the breaker a run failed (never for a cancel: Stop all, a shutdown, and never an
// infrastructure failure while the drain is on: a forced deploy restarts the runner under the runs, which
// is the deploy interrupting them, even when no requeue is left for the item and it is blocked).
func (d *Dispatcher) countFailure(r live, reason string) {
	if reason == ReasonInterrupted || (r.infra != "" && d.Draining()) {
		return
	}
	kind := breaker.KindTask
	if r.infra != "" {
		kind = breaker.KindInfra
		reason = r.infra + ": " + reason
	}
	project := r.ProjectID
	if IsRoutineItem(r.ItemID) {
		project = "" // a routine is not the project's task: only infrastructure failures count
		if kind != breaker.KindInfra {
			return
		}
	}
	item := r.ItemID
	if strings.HasPrefix(item, LessonsItemPrefix) {
		item = LessonsItemPrefix // the breaker counts items: the reader of finished runs is one, however many it reads
	}
	if out := d.br().RecordItemFailure(project, item, reason, kind); out.ProjectSkipped {
		slog.Warn("dispatch: project skipped after repeated failures", "project", r.ProjectID, "until", out.Until)
	}
}

// RequeuedNote ends the reason of a run requeueInfra put back to Ready. A satellite from before
// runs.cause says it only this way.
const RequeuedNote = " (infrastructure failure; requeued)"

// requeueInfra puts the item of a run that failed for an infrastructure reason back to Ready with a
// delay (5 to 15 minutes, random) instead of blocking it, a bounded number of times. It returns false
// when the item must be blocked instead (no retries left, the item moved, the dispatcher is stopping).
func (d *Dispatcher) requeueInfra(r live, res RunResult, reason, kind string) bool {
	if d.NoAutoRetry || r.ctx == nil || r.ctx.Err() != nil || IsRoutineItem(r.ItemID) {
		return false
	}
	if !requeueable(kind) {
		return false
	}
	after, ok, n := d.br().NoteInfraRetry(r.ProjectID, r.ItemID, kind+": "+reason)
	if !ok {
		r.infra = kind
		d.block(r, fmt.Sprintf("%s (infrastructure failure %d, no retries left)", reason, n))
		return true
	}
	if !d.endFailed(r, reason+RequeuedNote, CauseRequeued) {
		return true
	}
	note := fmt.Sprintf("infrastructure failure (%s), retrying after %s (attempt %d of %d; run %s, log %s)",
		kind, after.Format("15:04"), n, d.Cfg.Dispatch.Breaker.RetryMax, r.ID, r.logDir+"/agent.log")
	if msg := agentMessage(res.Summary); msg != "" {
		note += ". Agent's last message: " + msg
	}
	if _, err := setItem(d.DB, r.proj, r.ItemID, backlog.Ready, stillInProgress, map[string]string{backlog.KeyBlocked: note}); err != nil &&
		!errors.Is(err, errItemMoved) {
		backlogFailed(d.DB, r.Run, err)
	}
	_ = events.Record(d.DB, "run_requeued", r.ProjectID, fmt.Sprintf("%s %s: %s; retrying after %s (run %s)", r.ItemID, kind, oneLine(reason, 120), after.Format("15:04"), r.ID))
	r.infra = kind
	d.countFailure(r, reason)
	return true
}

// requeueInterrupted handles a run that ended because Baton is shutting down (a deploy, a
// restart): its item goes back to Ready once, never twice (the second time it is blocked with
// the reason). It returns false when the caller must block it.
func (d *Dispatcher) requeueInterrupted(r live, reason string) bool {
	if IsRoutineItem(r.ItemID) || !d.br().RestartRequeue(r.ProjectID, r.ItemID) {
		return false
	}
	if !d.endFailed(r, reason, CauseRequeued) {
		return true
	}
	note := fmt.Sprintf("%s by a restart; requeued once (run %s, log %s)", reason, r.ID, r.logDir+"/agent.log")
	if _, err := setItem(d.DB, r.proj, r.ItemID, backlog.Ready, stillInProgress, map[string]string{backlog.KeyBlocked: note}); err != nil &&
		!errors.Is(err, errItemMoved) {
		backlogFailed(d.DB, r.Run, err)
	}
	_ = events.Record(d.DB, "run_requeued", r.ProjectID, fmt.Sprintf("%s interrupted by a restart; requeued (run %s)", r.ItemID, r.ID))
	return true
}

func (d *Dispatcher) heldReason(projectID string) string {
	if sk, ok := d.br().ProjectSkip(projectID); ok {
		return sk.Text()
	}
	return ""
}

// ProjectBreaker returns why the breaker holds a project back ("" = it does not); the Projects view shows it.
func (d *Dispatcher) ProjectBreaker(projectID string) string { return d.heldReason(projectID) }

// ResetBreaker is the owner's reset (browser button, Telegram /resume): the global breaker and every
// project's skip end. who names him for the audit event. It reports whether anything was tripped or skipped.
func (d *Dispatcher) ResetBreaker(who string) bool {
	skipped := len(d.br().Skipped())
	tripped := d.br().Reset(who)
	return tripped || skipped > 0
}

// infraKind is the transient kind of a failed run when the platform, not the task, failed ("" = a task failure).
func infraKind(res RunResult, r live, d *Dispatcher) string {
	if res.Err == nil || (r.remote != nil && r.remote.importErr != nil) {
		return ""
	}
	if kind := transientKind(res.Err, res.Summary, logTail(r.logDir), d.committed(r)); IsInfra(kind) {
		return kind
	}
	return ""
}
