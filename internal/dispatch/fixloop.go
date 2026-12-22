package dispatch

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"baton/internal/gate"
)

// gateFixChars bounds the gate report a fix run's prompt carries (its end: the failing checks'
// details come last).
const gateFixChars = 6000

// fixGate starts the one fix run of a run whose gates failed (T-70 a): on the same branch, with the
// gate's report and the instruction to change only what the failing checks need. Never for a run that
// is itself an automatic retry (so an item gets at most one fix run, #security and #prod included),
// never for a routine run, and not with fix_runs = 0. The failed run counts for the breaker only when
// the fix run fails too (it blocks then) or cannot start. It returns false when no fix run is due.
func (d *Dispatcher) fixGate(r live, res RunResult, report string) bool {
	if d.Cfg.Dispatch.FixRuns < 1 || d.NoAutoRetry || r.RetryOf != "" || r.ctx == nil || r.ctx.Err() != nil ||
		strings.HasPrefix(r.ItemID, RoutineItemPrefix) {
		return false
	}
	return d.retryNowWith(r, res, "gates failed", retryPlan{kind: kindGateFix, previous: gateFixPrompt(r.ID, report), countIfNotStarted: true})
}

// gateFixPrompt is the "Previous attempt" section of a fix run.
func gateFixPrompt(runID, report string) string {
	if len(report) > gateFixChars {
		report = "[...]\n" + strings.ToValidUTF8(report[len(report)-gateFixChars:], "")
	}
	return fmt.Sprintf("The previous run of this item (%s) committed its work, but Baton's gate failed on it; its commits are already "+
		"on this branch. Make only the changes needed for the failing checks, nothing else, run `%s` to confirm, and commit. "+
		"If a failure is not caused by this item's code (a flaky test, a missing tool), commit nothing and say so in your last message.\n\n"+
		"The gate's report:\n```\n%s\n```", runID, GateTool, strings.ReplaceAll(report, "```", "'''"))
}

var (
	// alreadyRe: the agent's final message says the work exists already (T-70 c).
	alreadyRe = regexp.MustCompile(`(?i)\balready\b`)
	// shaRe: a commit id written in a message.
	shaRe = regexp.MustCompile(`\b[0-9a-fA-F]{7,40}\b`)
)

// maxClaimedSHAs bounds the commit ids of a message that are looked up.
const maxClaimedSHAs = 10

// ClaimsAlreadyDone reports whether an agent's final message says the work already exists and names
// a commit id. The runner gates a run without new commits only then.
func ClaimsAlreadyDone(summary string) bool {
	return alreadyRe.MatchString(summary) && shaRe.MatchString(summary)
}

// claimedWork is the commit a run without commits names as already holding the work: exactly one
// distinct commit of the repository among the ids in the agent's message. onBase: the commit is on
// the base branch already (nothing for review); otherwise it is on the run's branch after its base
// (an earlier run's work, which then goes through the gate). "" when the message makes no such claim,
// names no commit or several, or the commit is on neither: Baton does not guess.
func (d *Dispatcher) claimedWork(ctx context.Context, r live, summary string) (sha string, onBase bool) {
	if !ClaimsAlreadyDone(summary) {
		return "", false
	}
	found := map[string]bool{}
	for _, id := range shaRe.FindAllString(summary, maxClaimedSHAs) {
		if full, err := Git(ctx, r.env, r.root, "rev-parse", "--verify", "--quiet", strings.ToLower(id)+"^{commit}"); err == nil && full != "" {
			found[full] = true
		}
	}
	if len(found) != 1 {
		return "", false
	}
	for full := range found {
		sha = full
	}
	base := "refs/heads/" + r.BaseBranch
	if _, err := Git(ctx, r.env, r.root, "rev-parse", "--verify", "--quiet", base); err != nil {
		base = r.gateBase
	}
	if base != "" && isAncestor(ctx, r, sha, base) {
		return sha, true
	}
	if isAncestor(ctx, r, sha, "refs/heads/"+r.Branch) {
		return sha, false
	}
	return "", false
}

func isAncestor(ctx context.Context, r live, sha, of string) bool {
	_, err := Git(ctx, r.env, r.root, "merge-base", "--is-ancestor", sha, of)
	return err == nil
}

// blockDone blocks the item of a run that committed nothing because, as its agent says, the work is
// already on the base branch: nothing to review, and no failure for the breaker.
func (d *Dispatcher) blockDone(r live, sha, message string) {
	reason := fmt.Sprintf("no commit: the agent says the work is already on %s (commit %s); close the item, or send it back saying what is missing",
		r.BaseBranch, shortSHA(sha))
	if !d.endRunAs(r.ID, StateRunning, StateFailed, reason, CauseAlreadyDone) {
		superseded(r.Run)
		return
	}
	d.blockItem(r, reason, message)
}

// ReasonAlreadyThere is the reason of a run that reached review without a commit of its own: the work
// was already on its branch. Such a run is never merged automatically (NoNewWork).
const ReasonAlreadyThere = "no new commit: the work was already on the branch"

// NoNewWork reports whether a run in review brought no commit of its own (ReasonAlreadyThere): the owner
// reviews it, the autopilot never merges it.
func NoNewWork(r Run) bool { return r.Reason == ReasonAlreadyThere }

// unscannedRe finds the warning line of files the TLS scan could not read in a gate report.
var unscannedRe = regexp.MustCompile(`(?m)^warn\s+` + regexp.QuoteMeta(gate.ScanUnscanned) + `\b`)

// NeedsLook reports whether a run's gate warned about files the TLS scan could not read (too large or
// binary): no automatic check covered them, so the owner looks at them and the autopilot never merges.
func NeedsLook(r Run) bool { return unscannedRe.MatchString(r.Gates) }

// sentBackWork reports whether tip is the work of an earlier run of the item that the owner sent back
// or discarded: the run that followed that one on the same branch started at tip. When the runs
// cannot be read it says yes (the item is blocked, not sent to review).
func (d *Dispatcher) sentBackWork(r live, tip string) bool {
	rows, err := d.DB.Query(`SELECT state, branch, start_sha FROM runs WHERE project_id = ? AND item_id = ? ORDER BY started, rowid`,
		r.ProjectID, r.ItemID)
	if err != nil {
		return true
	}
	defer func() { _ = rows.Close() }()
	prevBack := false
	for rows.Next() {
		var st, branch, start string
		if err := rows.Scan(&st, &branch, &start); err != nil {
			return true
		}
		if prevBack && branch == r.Branch && start == tip {
			return true
		}
		prevBack = (st == StateSentBack || st == StateDiscarded) && branch == r.Branch
	}
	return rows.Err() != nil
}

func shortSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}
