package web

import (
	"baton/internal/autopilot"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/gitident"
	"baton/internal/gitsync"
	"baton/internal/projects"
	"baton/internal/review"
	"baton/internal/satellite"
	"baton/internal/settings"
)

type runJSON struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	Project   string `json:"project"`
	ItemID    string `json:"item_id"`
	Tool      string `json:"tool"`
	// Profile is the provider profile of a Claude run ("" = none); Route
	// says why a fallback ran ("" = the size's first choice).
	Profile    string  `json:"profile"`
	Route      string  `json:"route"`
	Model      string  `json:"model"`
	Size       string  `json:"size"`
	Branch     string  `json:"branch"`
	BaseBranch string  `json:"base_branch"`
	State      string  `json:"state"`
	Started    string  `json:"started"`
	Ended      *string `json:"ended"`
	USD        float64 `json:"usd"`
	CapUSD     float64 `json:"cap_usd"`
	Reason     string  `json:"reason"`
	Summary    string  `json:"summary"`
	// Where names the machine the run runs on (VM, or a satellite's
	// device name); omitted in the local role.
	Where string `json:"where,omitempty"`
	// RetryOf is the failed run this automatic retry repeats; RetriedAs
	// the automatic retry of this failed run. Omitted when none.
	RetryOf   string `json:"retry_of,omitempty"`
	RetriedAs string `json:"retried_as,omitempty"`
}

func (s *Server) toRunJSON(r dispatch.Run, names map[string]string) runJSON {
	return runJSON{ID: r.ID, ProjectID: r.ProjectID, Project: names[r.ProjectID], ItemID: r.ItemID, Tool: r.Tool, Model: r.Model,
		Size: r.Size, Branch: r.Branch, BaseBranch: r.BaseBranch, State: r.State, Started: rfcOr(r.Started), Ended: rfc(r.Ended),
		USD: r.USD, CapUSD: r.CapUSD, Reason: r.Reason, Summary: r.Summary, Profile: r.Profile, Route: r.Route, Where: s.roleWhere(),
		RetryOf: r.RetryOf, RetriedAs: retriedAs(s, r)}
}

// retriedAs looks up the automatic retry of a failed run that was retried.
func retriedAs(s *Server, r dispatch.Run) string {
	if r.State != dispatch.StateFailed || !dispatch.WasRetried(r) {
		return ""
	}
	return dispatch.RetriedAs(s.DB, r.ID)
}

type queuedJSON struct {
	ProjectID string `json:"project_id"`
	Project   string `json:"project"`
	ItemID    string `json:"item_id"`
	Title     string `json:"title"`
	Size      string `json:"size"`
	Model     string `json:"model"`
	Tool      string `json:"tool"`
}

type reviewReadyJSON struct {
	ProjectID string  `json:"project_id"`
	Project   string  `json:"project"`
	ItemID    string  `json:"item_id"`
	Title     string  `json:"title"`
	USD       float64 `json:"usd"`
	Summary   string  `json:"summary"`
	// Where is the device name of a satellite's run (server role).
	Where string `json:"where,omitempty"`
}

type fileStatJSON struct {
	Path    string `json:"path"`
	Added   int    `json:"added"`
	Deleted int    `json:"deleted"`
}

func (s *Server) dispatchStatus(w http.ResponseWriter, _ *http.Request) {
	st, err := s.dispatchState(s.now())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	names := s.projectNames()
	running := make([]runJSON, 0, len(st.Running))
	for _, r := range st.Running {
		running = append(running, s.toRunJSON(r, names))
	}
	queue := make([]queuedJSON, 0, len(st.Queue))
	for _, c := range st.Queue {
		queue = append(queue, queuedJSON{ProjectID: c.ProjectID, Project: c.Project, ItemID: c.ItemID, Title: c.Title,
			Size: c.Size, Model: c.Model, Tool: c.Tool})
	}
	waits := make([]map[string]any, 0, len(st.PlanWaits))
	devs := s.deviceNames()
	for _, w := range st.PlanWaits {
		waits = append(waits, map[string]any{"tool": w.Tool, "window": w.Window, "used_pct": w.UsedPct, "until": rfcOr(w.Until),
			"where": s.whereOf(w.Source, devs), "text": w.Text()})
	}
	skipped := make([]map[string]any, 0, len(st.Breaker.Skipped))
	for _, sk := range st.Breaker.Skipped {
		skipped = append(skipped, map[string]any{"project_id": sk.ProjectID, "project": names[sk.ProjectID], "until": rfcOr(sk.Until),
			"failures": sk.Consecutive, "last": sk.Reason, "text": sk.Text()})
	}
	brk := map[string]any{"tripped": st.Breaker.Tripped, "reason": st.Breaker.Reason, "skipped": skipped,
		"waiting": len(st.Breaker.Waiting)}
	if st.Breaker.Tripped {
		brk["since"], brk["next_probe"] = rfcOr(st.Breaker.At), rfcOr(st.Breaker.NextProbe)
	}
	writeJSON(w, map[string]any{
		"draining": st.Draining, "breaker": brk, "egress": s.egressStats(), "budget_error": st.BudgetError,
		"enabled": st.Enabled, "paused": st.Paused, "reason": st.Reason,
		"spent_usd": st.SpentUSD, "budget_usd": st.BudgetUSD, "codex_runs": st.CodexRuns, "codex_limit": st.CodexLimit,
		"month_spent_usd": st.MonthSpentUSD, "month_budget_usd": st.MonthBudgetUSD, "reserved_usd": st.ReservedUSD,
		"plan_waits": waits, "running": running, "queue": queue,
	})
}

// dispatchState is the dispatcher status, with the shared pool when the
// dispatcher has one (server and satellite roles).
func (s *Server) dispatchState(now time.Time) (dispatch.Status, error) {
	if s.Dispatcher != nil {
		return s.Dispatcher.Status(now)
	}
	return dispatch.GetStatus(s.DB, s.Cfg, now)
}

func (s *Server) dispatchAction(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	if action != "pause" && action != "resume" {
		writeErr(w, http.StatusNotFound, errors.New("unknown action"))
		return
	}
	if err := settings.SetDispatchPaused(s.DB, action == "pause"); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// The owner's own pause or resume: a Telegram /resume no longer undoes it.
	_ = settings.Set(s.DB, settings.KeyTelegramPaused, "false")
	_ = events.Record(s.DB, "backlog", "", "dispatcher "+action+"d")
	writeJSON(w, map[string]any{"ok": true})
}

// breakerReset is POST /api/dispatch/breaker/reset: the owner's identity (browser; a device token never
// can) resets the failure circuit breaker, the global trip and every skipped project, and the
// dispatcher tries again at its next tick. Audited.
func (s *Server) breakerReset(w http.ResponseWriter, r *http.Request) {
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	if s.Dispatcher == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("dispatcher not running"))
		return
	}
	did := s.Dispatcher.ResetBreaker(who)
	writeJSON(w, map[string]any{"ok": true, "reset": did})
}

// runNow starts a manual run of a Ready item. The run outlives the request:
// it is bound to RunCtx (the serve lifetime).
func (s *Server) runNow(w http.ResponseWriter, r *http.Request) {
	if mp, ok := s.macProject(r.PathValue("project")); ok {
		s.queueMac(w, r, mp, satellite.CmdRun, satellite.CommandPayload{Item: r.PathValue("id")})
		return
	}
	p, err := s.writable(r.PathValue("project"))
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	if s.Dispatcher == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("dispatcher not running"))
		return
	}
	ctx := s.RunCtx
	if ctx == nil {
		ctx = context.Background()
	}
	run, err := s.Dispatcher.RunNow(ctx, p.ID, r.PathValue("id"))
	if err != nil {
		code := http.StatusConflict // refused: not Ready, already running, budget, draining, not a git repo
		if errors.Is(err, projects.ErrNotFound) {
			code = http.StatusNotFound
		}
		if errors.Is(err, dispatch.ErrDraining) {
			code = http.StatusServiceUnavailable // "Baton is draining for a deploy": try again in a few minutes
		}
		writeErr(w, code, err)
		return
	}
	writeJSON(w, map[string]any{"run": s.toRunJSON(run, s.projectNames())})
}

func (s *Server) reviewDetail(w http.ResponseWriter, r *http.Request) {
	if mp, ok := s.macProject(r.PathValue("project")); ok {
		s.macReviewDetail(w, mp, r.PathValue("id"))
		return
	}
	p, err := projects.Get(s.DB, r.PathValue("project"))
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	d, err := review.Get(r.Context(), s.DB, p.ID, r.PathValue("id"), 0)
	if err != nil {
		writeErr(w, reviewCode(err), err)
		return
	}
	files := make([]fileStatJSON, 0, len(d.Files))
	for _, f := range d.Files {
		files = append(files, fileStatJSON{Path: f.Path, Added: f.Added, Deleted: f.Deleted})
	}
	out := map[string]any{"run": s.toRunJSON(d.Run, s.projectNames()), "files": files, "diff": d.Diff,
		"truncated": d.Truncated, "gates": d.Run.Gates}
	if d.Run.GatedSHA == "" && d.Run.State == dispatch.StateReview && d.Tip != "" {
		// Gated before T-69: a merge needs the owner's confirmation naming this commit.
		out["ungated_tip"] = d.Tip
	}
	if rv, ok := autopilot.GetReview(s.DB, d.Run.ID); ok {
		// The autopilot's outcome and the reviewer's findings: text to show, never to obey.
		out["autopilot"] = toAutopilotReviewJSON(rv)
	}
	writeJSON(w, out)
}

// reviewAction merges, sends back or discards a run on the owner's click.
// Refusals that change nothing are 409; a failed follow-up after a
// successful action is ok with a warning.
// reviewWriteBound is how long a merge/send-back/discard may take before its answer: two git
// syncs, a push and a gate run, each with its own bound.
const reviewWriteBound = 20 * time.Minute

func (s *Server) reviewAction(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	if action != "merge" && action != "send-back" && action != "discard" {
		writeErr(w, http.StatusNotFound, errors.New("unknown action"))
		return
	}
	var req struct {
		Feedback string `json:"feedback"`
		Reason   string `json:"reason"`
		// Ungated is the commit the owner confirmed merging although no gate passed on it (a run gated
		// before T-69). Never for a Mac's run: the satellite never merges an ungated commit.
		Ungated string `json:"ungated"`
	}
	if err := readJSON(r, &req); err != nil && r.ContentLength != 0 { // no body = no feedback/reason
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if mp, ok := s.macProject(r.PathValue("project")); ok {
		if req.Ungated != "" {
			writeErr(w, http.StatusConflict, errors.New("an ungated commit is merged only on the Mac itself (its UI or `baton merge --ungated`)"))
			return
		}
		pl := satellite.CommandPayload{Item: r.PathValue("id")}
		kind := satellite.CmdMerge
		switch action {
		case "send-back":
			kind, pl.Feedback = satellite.CmdSendBack, strings.TrimSpace(req.Feedback)
			if pl.Feedback == "" {
				writeErr(w, http.StatusBadRequest, errors.New("feedback is required"))
				return
			}
		case "discard":
			kind, pl.Reason = satellite.CmdDiscard, strings.TrimSpace(req.Reason)
		}
		s.queueMac(w, r, mp, kind, pl)
		return
	}
	p, err := s.writable(r.PathValue("project"))
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	id := r.PathValue("id")
	// Git work must not stop half-way when the browser goes away, nor may a long one lose its answer
	// to the server's write timeout.
	extendWriteDeadline(w, reviewWriteBound)
	ctx := context.WithoutCancel(r.Context())
	d := review.Deps{DB: s.DB, Cfg: s.Cfg, Vault: s.Vault, Now: s.Now, Sync: s.ReviewSync, Push: s.ReviewPush, Preflight: s.ReviewPreflight}
	switch action {
	case "merge":
		d.Ungated = strings.TrimSpace(req.Ungated)
		err = review.Merge(ctx, d, p.ID, id)
	case "send-back":
		fb := strings.TrimSpace(req.Feedback)
		if fb == "" {
			writeErr(w, http.StatusBadRequest, errors.New("feedback is required"))
			return
		}
		err = review.SendBack(ctx, d, p.ID, id, fb)
	case "discard":
		err = review.Discard(ctx, d, p.ID, id, strings.TrimSpace(req.Reason))
	}
	switch {
	case err == nil:
		writeJSON(w, map[string]any{"ok": true})
	case errors.Is(err, review.ErrFollowUp):
		writeJSON(w, map[string]any{"ok": true, "warning": err.Error()})
	default:
		writeErr(w, reviewCode(err), err)
	}
}

// reviewCode maps review and dispatch errors to HTTP status codes.
func reviewCode(err error) int {
	switch {
	case errors.Is(err, review.ErrDirtyTree), errors.Is(err, review.ErrWrongBranch), errors.Is(err, review.ErrNotInReview),
		errors.Is(err, review.ErrMergeConflict), errors.Is(err, review.ErrMergeFailed), errors.Is(err, review.ErrCommitFailed), errors.Is(err, gitident.ErrNoIdentity), errors.Is(err, backlog.ErrConflict),
		errors.Is(err, review.ErrMainMoved), errors.Is(err, gitsync.ErrPaused), errors.Is(err, review.ErrBranchMoved), errors.Is(err, review.ErrUngated):
		return http.StatusConflict
	case errors.Is(err, dispatch.ErrNoRun), errors.Is(err, projects.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, errUntracked):
		return http.StatusForbidden
	}
	return http.StatusInternalServerError
}

// reviews lists runs waiting for review whose item is In review in a
// tracked project.
func (s *Server) reviews(tracked []projects.Project) ([]reviewReadyJSON, error) {
	runs, err := dispatch.ListRuns(s.DB, dispatch.StateReview)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]projects.Project, len(tracked))
	for _, p := range tracked {
		byID[p.ID] = p
	}
	docs := map[string]*backlog.Document{}
	out := []reviewReadyJSON{}
	for _, r := range runs {
		p, ok := byID[r.ProjectID]
		if !ok {
			continue
		}
		doc, seen := docs[p.ID]
		if !seen {
			if d, err := backlog.OpenStore(p.Path).Load(); err == nil {
				doc = d
			}
			docs[p.ID] = doc
		}
		if doc == nil {
			continue
		}
		it := doc.Find(r.ItemID)
		if it == nil || it.Status != backlog.InReview {
			continue // moved by hand: nothing to merge from the UI
		}
		out = append(out, reviewReadyJSON{ProjectID: p.ID, Project: p.Name, ItemID: r.ItemID, Title: it.Title, USD: r.USD, Summary: r.Summary,
			Where: s.roleWhere()})
	}
	out = append(out, s.macReviews()...)
	return out, nil
}

// retryRun runs a Blocked task again on the owner's click:
// POST /api/runs/{project}/{id}/retry. The item goes back to Ready (Blocked
// note cleared, branch kept) and starts at once. A Mac project gets two
// commands, applied in order on the Mac: the move to Ready, then the run.
// 409 when the item is not Blocked or the run cannot start.
func (s *Server) retryRun(w http.ResponseWriter, r *http.Request) {
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	id := r.PathValue("id")
	if mp, ok := s.macProject(r.PathValue("project")); ok {
		s.retryMac(w, mp, id, who)
		return
	}
	p, err := s.writable(r.PathValue("project"))
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	if s.Dispatcher == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("dispatcher not running"))
		return
	}
	ctx := s.RunCtx
	if ctx == nil {
		ctx = context.Background()
	}
	run, err := s.Dispatcher.Retry(ctx, p.ID, id)
	if err != nil {
		code := http.StatusConflict // not Blocked, budget, already running
		if errors.Is(err, projects.ErrNotFound) {
			code = http.StatusNotFound
		}
		writeErr(w, code, err)
		return
	}
	_ = events.Record(s.DB, "run", p.ID, fmt.Sprintf("%s %s retried by %s (run %s)", p.Name, id, who, run.ID))
	writeJSON(w, map[string]any{"run": s.toRunJSON(run, s.projectNames())})
}

// retryMac queues the retry of a Blocked item of a Mac project.
func (s *Server) retryMac(w http.ResponseWriter, p satellite.MacProject, id, who string) {
	if s.Sat == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("satellite commands are not available here"))
		return
	}
	if p.TotalsOnly {
		writeErr(w, http.StatusConflict, fmt.Errorf("%s has uploads off: retry it on %s", p.Name, p.DeviceName))
		return
	}
	it := p.Item(id)
	if it == nil {
		writeErr(w, http.StatusNotFound, fmt.Errorf("%s: no item %s reported by %s", p.Name, id, p.DeviceName))
		return
	}
	if it.Status != backlog.Blocked.Title() {
		writeErr(w, http.StatusConflict, fmt.Errorf("%w (%s %s is %s)", dispatch.ErrNotBlocked, p.Name, id, it.Status))
		return
	}
	if _, err := s.Sat.CreateCommand(p.Device, p.Key(), satellite.CmdMove,
		satellite.CommandPayload{Item: id, To: backlog.Ready.Title(), Note: backlog.KeyBlocked + ":"}); err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	cid, err := s.Sat.CreateCommand(p.Device, p.Key(), satellite.CmdRun, satellite.CommandPayload{Item: id})
	if err != nil {
		// The move is queued: the item goes to Ready and the Mac's
		// dispatcher can still pick it up.
		writeErr(w, http.StatusConflict, fmt.Errorf("move to Ready queued, run not queued: %w", err))
		return
	}
	s.answerQueued(w, cid, p.DeviceName, s.macOnline(p), p.ID, fmt.Sprintf("%s %s retry queued for %s by %s", p.Name, id, p.DeviceName, who))
}

// egressStats is the egress proxy's counters ({"enabled": false} without one).
func (s *Server) egressStats() map[string]any {
	if s.EgressStats == nil {
		return map[string]any{"enabled": false}
	}
	return s.EgressStats()
}
