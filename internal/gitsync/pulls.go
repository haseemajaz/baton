package gitsync

// A pull request per run branch (T-77, server.forgejo_pulls): the owner reviews a
// run in Forgejo and a listed reviewer's "Request changes" sends the item back
// with the review as its note.

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"baton/internal/backlog"
	"baton/internal/events"
	"baton/internal/projects"
)

// Pulls wires the pull request step of the sync loop; a nil Syncer.Pulls turns it off.
type Pulls struct {
	Forgejo func() (Forgejo, error)
	// SendBack returns the item in review to Ready with note as the owner's feedback.
	SendBack func(ctx context.Context, projectID, itemID, note string) error

	mu      sync.Mutex          // the sync loop and the autopilot both come here
	logins  map[string]string   // URL and token -> the token's own login
	retries map[string]apiRetry // project id, space, branch
	failing map[string]bool     // project id -> the event of this outage is recorded
}

type apiRetry struct {
	failures int
	until    time.Time
	err      error
}

// apiError is a failed Forgejo call: only those are retried with a growing delay.
type apiError struct{ err error }

func (e apiError) Error() string { return e.err.Error() }
func (e apiError) Unwrap() error { return e.err }

// PullRun is a run in review whose branch is on Forgejo.
type PullRun struct{ RunID, ItemID, Branch, Base string }

const (
	// maxNote bounds the feedback note in runes: it is one line of BACKLOG.md and part of a prompt.
	maxNote = 6000
	// maxPages bounds one listing.
	maxPages = 20
	// The delay after a failed API call, doubled for each further one.
	apiRetryFirst = time.Minute
	apiRetryMax   = time.Hour

	reviewRequestChanges = "REQUEST_CHANGES"
	reviewApproved       = "APPROVED"
)

type pullJSON struct {
	Number int    `json:"number"`
	State  string `json:"state"`
	Head   struct {
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

type userJSON struct {
	Login string `json:"login"`
}

type reviewJSON struct {
	ID        int64     `json:"id"`
	State     string    `json:"state"`
	Body      string    `json:"body"`
	User      userJSON  `json:"user"`
	Dismissed bool      `json:"dismissed"`
	Comments  int       `json:"comments_count"`
	Commit    string    `json:"commit_id"`
	Submitted time.Time `json:"submitted_at"`
}

type reviewCommentJSON struct {
	ID       int64    `json:"id"`
	Path     string   `json:"path"`
	Position int      `json:"position"`
	Body     string   `json:"body"`
	User     userJSON `json:"user"`
}

// listAll reads every page of a listing.
func listAll[T any](ctx context.Context, f Forgejo, path, query string) ([]T, error) {
	var all []T
	for page := 1; page <= maxPages; page++ {
		var got []T
		p := fmt.Sprintf("%s?%slimit=50&page=%d", path, query, page)
		status, err := f.do(ctx, http.MethodGet, p, nil, &got)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("forgejo: GET %s: HTTP %d", path, status)
		}
		if len(got) == 0 {
			return all, nil
		}
		all = append(all, got...)
	}
	// A cut listing could hide a reviewer's latest verdict.
	return nil, fmt.Errorf("forgejo: GET %s: more than %d pages", path, maxPages)
}

// openPull opens a pull request of head into base, or returns the open one.
func (f Forgejo) openPull(ctx context.Context, repo, head, base, title, body string) (int, error) {
	req, err := json.Marshal(map[string]string{"head": head, "base": base, "title": title, "body": body})
	if err != nil {
		return 0, err
	}
	var created pullJSON
	status, err := f.do(ctx, http.MethodPost, repo+"/pulls", req, &created)
	switch {
	case err != nil:
		return 0, err
	case status == http.StatusCreated && created.Number > 0:
		return created.Number, nil
	case status != http.StatusConflict:
		return 0, fmt.Errorf("forgejo: open pull request of %s: HTTP %d", head, status)
	}
	open, err := listAll[pullJSON](ctx, f, repo+"/pulls", "state=open&")
	if err != nil {
		return 0, err
	}
	for _, p := range open {
		if p.Head.Ref == head && p.Base.Ref == base {
			return p.Number, nil
		}
	}
	return 0, fmt.Errorf("forgejo: open pull request of %s: conflict, and no open one found", head)
}

// pullRow is a row of run_pulls.
type pullRow struct {
	branch, repo, item, seen, pendingRun, pendingKeys string
	number                                            int
}

func (s *Syncer) pullRows(projectID string) ([]pullRow, error) {
	rows, err := s.DB.Query(`SELECT branch, repo, item_id, seen, pending_run, pending_keys, number FROM run_pulls WHERE project_id = ? ORDER BY branch`, projectID)
	if err != nil {
		return nil, fmt.Errorf("gitsync: pull requests: %w", err)
	}
	var out []pullRow
	for rows.Next() {
		var r pullRow
		if err := rows.Scan(&r.branch, &r.repo, &r.item, &r.seen, &r.pendingRun, &r.pendingKeys, &r.number); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("gitsync: pull requests: %w", err)
		}
		out = append(out, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("gitsync: pull requests: %w", err)
	}
	return out, nil
}

func (s *Syncer) forgejoRepo(projectID string) (string, error) {
	var key string
	err := s.DB.QueryRow(`SELECT COALESCE(forgejo_repo, '') FROM project_home WHERE project_id = ?`, projectID).Scan(&key)
	return key, err
}

// ReviewPulls (server role, server.forgejo_pulls) gives every run in review a
// pull request, sends back the items a reviewer of server.forgejo_reviewers
// asks changes on, and closes the pull requests of merged and discarded runs.
// A failing run does not stop the others; ctx bounds the whole step.
func (s *Syncer) ReviewPulls(ctx context.Context, p projects.Project, runs []PullRun) error {
	if s.Pulls == nil || !s.Cfg.Server.ForgejoPulls {
		return nil
	}
	rows, err := s.pullRows(p.ID)
	if err != nil || (len(runs) == 0 && len(rows) == 0) {
		return err
	}
	var errs []error
	// Before anything can be sent again: what a crash left half done.
	for _, row := range rows {
		if row.pendingRun != "" {
			errs = append(errs, s.reconcilePull(p, row))
		}
	}
	key, err := s.forgejoRepo(p.ID)
	if err != nil {
		return fmt.Errorf("gitsync: forgejo repo of %s: %w", p.Name, err)
	}
	owner, name, ok := strings.Cut(key, "/")
	if !ok {
		return errors.Join(errs...)
	}
	f, err := s.Pulls.Forgejo()
	if err != nil {
		return err
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, r := range runs {
		live[r.Branch] = true
		if ctx.Err() != nil {
			continue
		}
		title := r.ItemID
		if it := doc.Find(r.ItemID); it != nil {
			title += " " + it.Title
		}
		errs = append(errs, s.tryPull(p, r.ItemID, r.Branch, func() error {
			return s.reviewPull(ctx, f, p, key, repoPathOf(owner, name), title, r)
		}))
	}
	for _, row := range rows {
		if live[row.branch] {
			continue
		}
		live[row.branch] = true
		var st string
		err := s.DB.QueryRow(`SELECT state FROM runs WHERE project_id = ? AND branch = ? ORDER BY started DESC, rowid DESC LIMIT 1`, p.ID, row.branch).Scan(&st)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			errs = append(errs, err)
		case (st == "merged" || st == "discarded") && ctx.Err() == nil:
			errs = append(errs, s.tryPull(p, row.item, row.branch, func() error { return s.closePull(ctx, f, p, row) }))
		}
	}
	s.Pulls.settle(p.ID, live)
	return errors.Join(errs...)
}

// tryPull runs one branch's step unless it waits after a failed API call, and
// records one event per project when Forgejo starts failing.
func (s *Syncer) tryPull(p projects.Project, item, branch string, step func() error) error {
	ps, key := s.Pulls, p.ID+" "+branch
	ps.mu.Lock()
	last := ps.retries[key]
	ps.mu.Unlock()
	if s.now().Before(last.until) {
		return last.err // the same text every round, so it is logged once
	}
	err := step()
	ps.mu.Lock()
	var api apiError
	report := false
	if errors.As(err, &api) && !errors.Is(err, context.Canceled) { // a shutdown is not an outage
		delay := apiRetryFirst << min(last.failures, 10)
		err = fmt.Errorf("%s %s: %w", p.Name, item, err)
		if ps.retries == nil {
			ps.retries, ps.failing = map[string]apiRetry{}, map[string]bool{}
		}
		ps.retries[key] = apiRetry{failures: last.failures + 1, until: s.now().Add(min(delay, apiRetryMax)), err: err}
		report, ps.failing[p.ID] = !ps.failing[p.ID], true
	} else {
		delete(ps.retries, key)
		if err != nil {
			err = fmt.Errorf("%s %s: %w", p.Name, item, err)
		}
	}
	ps.mu.Unlock()
	if report {
		_ = events.Record(s.DB, "pull_failed", p.ID, fmt.Sprintf("%s: Forgejo pull requests are failing, retried less and less often (up to hourly): %s", p.Name, cut(err.Error(), 200)))
	}
	return err
}

// settle forgets the delays of branches that are gone; with none left the next failure is a new outage.
func (ps *Pulls) settle(projectID string, live map[string]bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	left := false
	for key := range ps.retries {
		branch, ok := strings.CutPrefix(key, projectID+" ")
		switch {
		case !ok:
		case live[branch]:
			left = true
		default:
			delete(ps.retries, key)
		}
	}
	if !left {
		delete(ps.failing, projectID)
	}
}

// sentBack reports whether the send-back of a run has happened: the run left
// review, or its item did.
func (s *Syncer) sentBack(p projects.Project, itemID, runID string) (bool, error) {
	var st string
	err := s.DB.QueryRow(`SELECT state FROM runs WHERE id = ?`, runID).Scan(&st)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err == nil && st != "review" {
		return true, nil
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return false, err
	}
	it := doc.Find(itemID)
	return it != nil && it.Status != backlog.InReview, nil
}

// reconcilePull settles the pending marker of a send-back that was not recorded as done.
func (s *Syncer) reconcilePull(p projects.Project, row pullRow) error {
	done, err := s.sentBack(p, row.item, row.pendingRun)
	if err != nil {
		return err
	}
	seen := row.seen
	if done {
		seen = strings.TrimSpace(seen + " " + row.pendingKeys)
	}
	_, err = s.DB.Exec(`UPDATE run_pulls SET seen = ?, pending_run = '', pending_keys = '' WHERE project_id = ? AND branch = ?`, seen, p.ID, row.branch)
	return err
}

func (s *Syncer) closePull(ctx context.Context, f Forgejo, p projects.Project, row pullRow) error {
	owner, name, ok := strings.Cut(row.repo, "/")
	if ok {
		path := repoPathOf(owner, name) + "/pulls/" + strconv.Itoa(row.number)
		var cur pullJSON
		status, err := f.do(ctx, http.MethodGet, path, nil, &cur)
		switch {
		case err != nil:
			return apiError{err}
		case status == http.StatusNotFound:
		case status != http.StatusOK:
			return apiError{fmt.Errorf("forgejo: pull request #%d: HTTP %d", row.number, status)}
		case cur.State == "open":
			status, err = f.do(ctx, http.MethodPatch, path, []byte(`{"state":"closed"}`), nil)
			if err != nil {
				return apiError{err}
			}
			if status != http.StatusOK && status != http.StatusCreated {
				return apiError{fmt.Errorf("forgejo: close pull request #%d: HTTP %d", row.number, status)}
			}
			_ = events.Record(s.DB, "pull_closed", p.ID, fmt.Sprintf("%s: pull request #%d of %s closed", p.Name, row.number, row.item))
		}
	}
	_, err := s.DB.Exec(`DELETE FROM run_pulls WHERE project_id = ? AND branch = ?`, p.ID, row.branch)
	return err
}

func (s *Syncer) reviewPull(ctx context.Context, f Forgejo, p projects.Project, key, repo, title string, r PullRun) error {
	if !validAgentBranch(r.Branch) {
		return nil
	}
	var (
		number              int
		rowRepo, runID, was string
	)
	err := s.DB.QueryRow(`SELECT repo, number, run_id, seen FROM run_pulls WHERE project_id = ? AND branch = ?`, p.ID, r.Branch).
		Scan(&rowRepo, &number, &runID, &was)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if rowRepo != key { // no row, or the project was rekeyed to another repo
		number, was = 0, ""
	}
	// A new run looks whether the pull is still open. Within one run a pull the owner closed stays closed.
	if number != 0 && runID != r.RunID {
		var cur pullJSON
		status, err := f.do(ctx, http.MethodGet, repo+"/pulls/"+strconv.Itoa(number), nil, &cur)
		switch {
		case err != nil:
			return apiError{err}
		case status == http.StatusNotFound || (status == http.StatusOK && cur.State != "open"):
			number = 0
		case status != http.StatusOK:
			return apiError{fmt.Errorf("forgejo: pull request #%d: HTTP %d", number, status)}
		}
	}
	opened := number == 0
	if opened {
		base := r.Base
		if base == "" {
			base = BaseBranch(s.DB, p.ID)
		}
		body := fmt.Sprintf("Baton opened this for %s (run %s).\n\n"+
			"A review submitted as *Request changes* by a configured reviewer sends the item back to the agent. "+
			"Merge in Baton, not here: a merge here skips Baton's gates.", r.ItemID, r.RunID)
		if number, err = f.openPull(ctx, repo, r.Branch, base, title, body); err != nil {
			return apiError{err}
		}
		_ = events.Record(s.DB, "pull_opened", p.ID, fmt.Sprintf("%s: pull request #%d for %s", p.Name, number, r.ItemID))
	}
	seen := strings.Fields(was)
	save := func() error {
		_, err := s.DB.Exec(`INSERT INTO run_pulls (project_id, branch, repo, number, run_id, item_id, seen) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (project_id, branch) DO UPDATE SET repo = excluded.repo, number = excluded.number,
			run_id = excluded.run_id, item_id = excluded.item_id, seen = excluded.seen, pending_run = '', pending_keys = ''`,
			p.ID, r.Branch, key, number, r.RunID, r.ItemID, strings.Join(seen, " "))
		return err
	}
	if opened || runID != r.RunID {
		if err := save(); err != nil {
			return err
		}
	}
	// Nobody listed: whoever can comment on the repo must not be able to instruct an agent.
	if len(s.Cfg.Server.ForgejoReviewers) == 0 {
		return nil
	}
	trusted, ownListed, err := s.reviewers(ctx, f)
	if err != nil {
		return err
	}
	pull := repo + "/pulls/" + strconv.Itoa(number)
	open, err := openRequests(ctx, f, pull, trusted)
	if err != nil {
		return err
	}
	if len(open) == 0 {
		return ownListed
	}
	tip, err := s.git(ctx, p.Path, "rev-parse", "--verify", "--quiet", "refs/heads/"+r.Branch+"^{commit}")
	if err != nil {
		return fmt.Errorf("tip of %s: %w", r.Branch, err)
	}
	parts, fresh, stale, err := feedback(ctx, f, pull, open, strings.TrimSpace(tip), trusted, seen)
	if err != nil {
		return err
	}
	if len(stale) > 0 {
		seen = append(seen, stale...)
		_ = events.Record(s.DB, "pull_review_stale", p.ID, fmt.Sprintf("%s: %s not sent back: the review on pull request #%d was written on an earlier commit", p.Name, r.ItemID, number))
		if err := save(); err != nil {
			return err
		}
	}
	if len(fresh) == 0 {
		return ownListed
	}
	// The marker comes first: after a crash the next round sees whether this was delivered.
	if _, err := s.DB.Exec(`UPDATE run_pulls SET item_id = ?, pending_run = ?, pending_keys = ? WHERE project_id = ? AND branch = ?`,
		r.ItemID, r.RunID, strings.Join(fresh, " "), p.ID, r.Branch); err != nil {
		return err
	}
	if err := s.Pulls.SendBack(ctx, p.ID, r.ItemID, reviewNote(number, parts)); err != nil {
		err = fmt.Errorf("send back on the review of pull request #%d: %w", number, err)
		done, derr := s.sentBack(p, r.ItemID, r.RunID)
		if derr != nil {
			return errors.Join(err, derr) // the marker stays for the next round
		}
		if done {
			seen = append(seen, fresh...)
		}
		return errors.Join(err, save())
	}
	seen = append(seen, fresh...)
	return errors.Join(save(), ownListed)
}

// login is the user the token belongs to (the bot), asked once per token.
func (ps *Pulls) login(ctx context.Context, f Forgejo) (string, error) {
	key := f.URL + "\x00" + f.Token
	ps.mu.Lock()
	got := ps.logins[key]
	ps.mu.Unlock()
	if got != "" {
		return got, nil
	}
	var u userJSON
	status, err := f.do(ctx, http.MethodGet, "/api/v1/user", nil, &u)
	if err != nil {
		return "", apiError{err}
	}
	if status != http.StatusOK || u.Login == "" {
		return "", apiError{fmt.Errorf("forgejo: cannot tell whose token this is, so no review is trusted: GET /api/v1/user: HTTP %d (the token needs read:user)", status)}
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.logins == nil {
		ps.logins = map[string]string{}
	}
	ps.logins[key] = u.Login
	return u.Login, nil
}

// reviewers tells whose reviews count: the listed logins without the token's
// own, which never does (ownListed says so when it is listed).
func (s *Syncer) reviewers(ctx context.Context, f Forgejo) (trusted func(string) bool, ownListed, err error) {
	own, err := s.Pulls.login(ctx, f)
	if err != nil {
		return nil, nil, err
	}
	listed := func(login string) bool {
		return slices.ContainsFunc(s.Cfg.Server.ForgejoReviewers, func(r string) bool { return strings.EqualFold(r, login) })
	}
	if listed(own) {
		ownListed = fmt.Errorf("server.forgejo_reviewers lists %q, the login of Baton's own Forgejo token: its reviews are ignored, remove it", own)
	}
	return func(login string) bool { return !strings.EqualFold(login, own) && listed(login) }, ownListed, nil
}

// openRequests are the "Request changes" reviews still standing, oldest first:
// those a trusted reviewer submitted since their last approval, none when their
// latest verdict was dismissed. A plain comment is no verdict.
func openRequests(ctx context.Context, f Forgejo, pull string, trusted func(string) bool) ([]reviewJSON, error) {
	reviews, err := listAll[reviewJSON](ctx, f, pull+"/reviews", "")
	if err != nil {
		return nil, apiError{err}
	}
	slices.SortStableFunc(reviews, func(a, b reviewJSON) int {
		return cmp.Or(a.Submitted.Compare(b.Submitted), cmp.Compare(a.ID, b.ID))
	})
	var open []reviewJSON
	settled := map[string]bool{}
	for _, rv := range slices.Backward(reviews) {
		who := strings.ToLower(rv.User.Login)
		if settled[who] || !trusted(rv.User.Login) || (rv.State != reviewRequestChanges && rv.State != reviewApproved) {
			continue
		}
		if rv.State == reviewApproved || rv.Dismissed {
			settled[who] = true
			continue
		}
		open = append(open, rv)
	}
	slices.Reverse(open)
	return open, nil
}

// feedback is the unseen text of the open requests written on tip, one part per
// review body and line comment, with the keys it covers; stale are the unseen
// reviews of another commit. Every comment is checked against the reviewers by
// its own author: a reply by anyone joins an older review.
func feedback(ctx context.Context, f Forgejo, pull string, open []reviewJSON, tip string, trusted func(string) bool, seen []string) (parts, fresh, stale []string, err error) {
	add := func(key, text string) {
		parts = append(parts, strings.Join(strings.Fields(backlog.StripControl(text)), " "))
		fresh = append(fresh, key)
	}
	for _, rv := range open {
		k := "r" + strconv.FormatInt(rv.ID, 10)
		if !strings.EqualFold(rv.Commit, tip) {
			if !slices.Contains(seen, k) {
				stale = append(stale, k)
			}
			continue
		}
		if !slices.Contains(seen, k) {
			body := rv.Body
			if strings.TrimSpace(backlog.StripControl(body)) == "" {
				body = "changes requested"
			}
			add(k, rv.User.Login+": "+body)
		}
		if rv.Comments == 0 {
			continue
		}
		var comments []reviewCommentJSON
		path := fmt.Sprintf("%s/reviews/%d/comments", pull, rv.ID)
		status, err := f.do(ctx, http.MethodGet, path, nil, &comments)
		if err != nil {
			return nil, nil, nil, apiError{err}
		}
		if status != http.StatusOK {
			return nil, nil, nil, apiError{fmt.Errorf("forgejo: GET %s: HTTP %d", path, status)}
		}
		for _, c := range comments {
			k := "c" + strconv.FormatInt(c.ID, 10)
			if !trusted(c.User.Login) || slices.Contains(seen, k) || strings.TrimSpace(backlog.StripControl(c.Body)) == "" {
				continue
			}
			at := c.Path
			if c.Position > 0 {
				at += ":" + strconv.Itoa(c.Position)
			}
			add(k, at+": "+c.Body)
		}
	}
	return parts, fresh, stale, nil
}

// reviewNote joins the parts within maxNote runes. What does not fit is
// counted at the end, never dropped silently.
func reviewNote(number int, parts []string) string {
	const sep = " | "
	prefix := fmt.Sprintf("Review of pull request #%d: ", number)
	if all := prefix + strings.Join(parts, sep); utf8.RuneCountInString(all) <= maxNote {
		return all
	}
	more := func(n int) string { return fmt.Sprintf("%s%d more comments in pull request #%d", sep, n, number) }
	room := maxNote - utf8.RuneCountInString(prefix) - utf8.RuneCountInString(more(len(parts)))
	var kept []string
	left := 0
	for _, part := range parts {
		need := utf8.RuneCountInString(part)
		if len(kept) > 0 {
			need += len(sep)
		}
		switch {
		case need <= room:
			kept, room = append(kept, part), room-need
		case len(kept) == 0: // one part longer than the note: its start, and it counts as left out
			kept, room = append(kept, string([]rune(part)[:room-1])+"…"), 0
			left++
		default:
			left++
		}
	}
	return prefix + strings.Join(kept, sep) + more(left)
}

// ReviewObjection says why an automatic merge of the run must wait for its pull
// request ("" = nothing holds it). An error means it cannot be told.
func (s *Syncer) ReviewObjection(ctx context.Context, projectID, runID, branch string) (string, error) {
	if s.Pulls == nil || !s.Cfg.Server.ForgejoPulls || len(s.Cfg.Server.ForgejoReviewers) == 0 {
		return "", nil
	}
	key, err := s.forgejoRepo(projectID)
	if err != nil {
		return "", err
	}
	owner, name, ok := strings.Cut(key, "/")
	if !ok {
		return "", nil // no repo on Forgejo, so no pull request
	}
	var (
		rowRepo, rowRun string
		number          int
	)
	err = s.DB.QueryRow(`SELECT repo, number, run_id FROM run_pulls WHERE project_id = ? AND branch = ?`, projectID, branch).Scan(&rowRepo, &number, &rowRun)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (rowRepo != key || rowRun != runID)) {
		return "", errors.New("the run has no pull request yet")
	}
	if err != nil {
		return "", err
	}
	f, err := s.Pulls.Forgejo()
	if err != nil {
		return "", err
	}
	trusted, _, err := s.reviewers(ctx, f)
	if err != nil {
		return "", err
	}
	open, err := openRequests(ctx, f, repoPathOf(owner, name)+"/pulls/"+strconv.Itoa(number), trusted)
	if err != nil || len(open) == 0 {
		return "", err
	}
	return fmt.Sprintf("%s asks for changes on pull request #%d", open[0].User.Login, number), nil
}
