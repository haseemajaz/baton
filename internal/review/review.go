// Package review handles a finished agent run on the owner's click: show its
// diff, merge it locally (the one place Baton commits in a project repo),
// send it back with feedback, or discard it. Nothing is pushed unless
// Deps.Push is set (server role: main goes to Forgejo after a merge).
package review

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/gitident"
	"baton/internal/gitsync"
	"baton/internal/projects"
	"baton/internal/state"
)

// DefaultMaxDiff caps the unified diff returned by Get (bytes).
const DefaultMaxDiff = 400 * 1024

// MergeTrailer ends every merge commit Baton creates.
const MergeTrailer = "Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>"

// Errors. The first four mean nothing was changed (HTTP 409).
var (
	ErrDirtyTree     = errors.New("review: main working tree has uncommitted changes")
	ErrWrongBranch   = errors.New("review: main working tree is not on the run's base branch")
	ErrNotInReview   = errors.New("review: item is not waiting for review")
	ErrMergeConflict = errors.New("review: merge conflict; merge aborted, nothing changed")
	// ErrMergeFailed means git refused the merge for another reason than
	// conflicting files (git's reason follows); the merge was aborted.
	ErrMergeFailed = errors.New("review: merge failed, not a conflict; merge aborted, nothing changed")
	// ErrCommitFailed means the merge commit (e.g. the project's pre-commit
	// hook) failed; the merge was aborted and BACKLOG.md restored.
	ErrCommitFailed = errors.New("review: merge commit failed; merge aborted, nothing changed")
	// ErrFollowUp wraps failures after the main action succeeded (worktree
	// cleanup, brain history): show them as a warning.
	ErrFollowUp = errors.New("review: done, but a follow-up step failed")
	// ErrMainMoved means main moved on Forgejo while merging, twice: the
	// local merge was undone, nothing was lost, the item stays In review.
	ErrMainMoved = errors.New("review: main moved on Forgejo during the merge; merge undone, merge again")
	// ErrPreflight wraps a refusal of Deps.Preflight (T-49: the clone is not on the project's base
	// branch, for one); nothing changed and it can pass by itself.
	ErrPreflight = errors.New("preflight refused")
	// ErrBranchMoved: the run's branch is not at the commit that was judged (Deps.ExpectTip).
	ErrBranchMoved = errors.New("review: the run's branch moved after it was judged; nothing changed")
	// ErrUngated: the run has no gated commit (its gate ran before T-69 recorded one, or did not
	// pass); a merge needs the owner's confirmation naming the commit (Deps.Ungated). Nothing changed.
	ErrUngated = errors.New("review: gated before T-69: re-run the gate or confirm a merge of an ungated commit")
	// ErrStagedCheck: Deps.VerifyStaged refused what the merge would commit; merge aborted, nothing changed.
	ErrStagedCheck = errors.New("review: the merge result is not what was judged; merge aborted, nothing changed")
)

// errPushMoved: Deps.Push reported gitsync.ErrMoved and the merge was undone.
var errPushMoved = errors.New("review: push rejected, merge undone")

// Deps are the collaborators of the review actions.
type Deps struct {
	DB    *state.DB
	Cfg   config.Config
	Vault brain.Vault
	Now   func() time.Time
	// Who, when set, names who merges ("autopilot") in the merged event; "" = the owner's click.
	Who string
	// ExpectTip, when set, is the sha of the run branch that was judged: Merge refuses with
	// ErrBranchMoved when the branch points elsewhere, and merges exactly that commit. It must be the
	// run's gated commit (runs.gated_sha); unset, Merge expects that commit itself.
	ExpectTip string
	// Ungated is the commit the owner confirmed merging although no gate passed on it (a run gated
	// before T-69 recorded none); only his browser click or `baton merge --ungated <sha>` sets
	// it, never the satellite or the autopilot. It must be the branch's tip.
	Ungated string
	// VerifyStaged, when set, runs after `merge --no-commit` and before anything is committed, with
	// the main working tree: an error aborts the merge (ErrStagedCheck) and restores everything.
	VerifyStaged func(ctx context.Context, root string) error
	// OnMerged, when set, receives the sha of the merge commit Merge made (after the push); the
	// autopilot keeps it so the merge can be reverted.
	OnMerged func(sha string)
	// Sync brings the project's main up to date with Forgejo before a merge
	// (server role); nil = no sync.
	Sync func(ctx context.Context, p projects.Project) error
	// Push pushes branch (the run's base branch) after the merge commit
	// (server role); nil = nothing is pushed. An error wrapping
	// gitsync.ErrMoved undoes the merge, syncs and merges once more. It runs
	// while the BACKLOG.md lock is held: it must push only (Syncer.PushMain),
	// never take that lock (Syncer.Sync would deadlock).
	Push func(ctx context.Context, p projects.Project, branch string) error
	// Preflight, when set (server role), is asked before anything is merged
	// whether branch (the run's base) can be pushed at all; an error refuses
	// the merge and leaves the item In review (gitsync CheckBaseUpstream: the
	// base branch is gone from Forgejo). nil = no check.
	Preflight func(ctx context.Context, p projects.Project, branch string) error
	// ProjectBase, when set (server role), names the project's base branch (project_home.base_branch);
	// Revert refuses unless the main tree is on it. nil = no check (the local and satellite roles).
	ProjectBase func(ctx context.Context, p projects.Project) string
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// FileStat is one changed file of a run's branch.
type FileStat struct {
	Path           string
	Added, Deleted int
}

// Detail is what the review panel shows.
type Detail struct {
	Run       dispatch.Run
	Files     []FileStat
	Diff      string
	Truncated bool
	// Tip is the run branch's commit the files and diff show ("" = branch gone).
	Tip string
}

// bookkeeping files the dispatcher changes in the main tree; they may be
// dirty at merge time and go into the merge commit.
var bookkeeping = []string{"BACKLOG.md", "docs/backlog-archive.md"}

// Get returns the latest run of an item with its diff against the base
// branch (base...branch), capped at maxDiff bytes (<= 0: DefaultMaxDiff).
// A run whose branch is gone (merged, discarded) has no files or diff.
func Get(ctx context.Context, db *state.DB, projectID, itemID string, maxDiff int) (Detail, error) {
	if maxDiff <= 0 {
		maxDiff = DefaultMaxDiff
	}
	run, err := dispatch.GetRun(db, projectID, itemID)
	if err != nil {
		return Detail{}, err
	}
	d := Detail{Run: run}
	p, err := projects.Get(db, projectID)
	if err != nil {
		return d, err
	}
	tip, err := dispatch.Git(ctx, nil, p.Path, "rev-parse", "--verify", "--quiet", "refs/heads/"+run.Branch+"^{commit}")
	if err != nil || tip == "" {
		return d, nil //nolint:nilerr // branch gone: nothing to show
	}
	d.Tip = tip
	rng := run.BaseBranch + "..." + tip // what is shown is exactly the commit an ungated merge confirms
	if d.Files, err = numstat(ctx, p.Path, rng); err != nil {
		return d, err
	}
	diff, err := dispatch.Git(ctx, nil, p.Path, "diff", "--no-renames", "--no-color", rng)
	if err != nil {
		return d, err
	}
	if len(diff) > maxDiff {
		cut := diff[:maxDiff]
		if i := strings.LastIndexByte(cut, '\n'); i > 0 {
			cut = cut[:i+1]
		}
		diff, d.Truncated = cut, true
	}
	d.Diff = diff
	return d, nil
}

// FileStats returns the changed files of an item's latest run (names and
// line counts, never the diff); none when its branch is gone.
func FileStats(ctx context.Context, db *state.DB, projectID, itemID string) ([]FileStat, error) {
	run, err := dispatch.GetRun(db, projectID, itemID)
	if err != nil {
		return nil, err
	}
	p, err := projects.Get(db, projectID)
	if err != nil {
		return nil, err
	}
	if _, err := dispatch.Git(ctx, nil, p.Path, "show-ref", "--verify", "--quiet", "refs/heads/"+run.Branch); err != nil {
		return nil, nil //nolint:nilerr // branch gone: nothing to show
	}
	return numstat(ctx, p.Path, run.BaseBranch+"...refs/heads/"+run.Branch)
}

func numstat(ctx context.Context, root, rng string) ([]FileStat, error) {
	num, err := dispatch.Git(ctx, nil, root, "diff", "--no-renames", "--numstat", rng)
	if err != nil {
		return nil, err
	}
	var out []FileStat
	for line := range strings.SplitSeq(num, "\n") {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		a, _ := strconv.Atoi(parts[0]) // "-" for binary files -> 0
		del, _ := strconv.Atoi(parts[1])
		out = append(out, FileStat{Path: parts[2], Added: a, Deleted: del})
	}
	return out, nil
}

// target loads the project, the latest run and the item, and checks that
// the run is in one of states and the item in status.
func target(d Deps, projectID, itemID string, status backlog.Status, states ...string) (projects.Project, dispatch.Run, backlog.Item, error) {
	p, err := projects.Get(d.DB, projectID)
	if err != nil {
		return p, dispatch.Run{}, backlog.Item{}, err
	}
	run, err := dispatch.GetRun(d.DB, p.ID, itemID)
	if errors.Is(err, dispatch.ErrNoRun) {
		return p, run, backlog.Item{}, fmt.Errorf("%w: %s %s never ran", ErrNotInReview, p.Name, itemID)
	}
	if err != nil {
		return p, run, backlog.Item{}, err
	}
	if !slices.Contains(states, run.State) {
		return p, run, backlog.Item{}, fmt.Errorf("%w: run %s is %s", ErrNotInReview, run.ID, run.State)
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return p, run, backlog.Item{}, err
	}
	it := doc.Find(itemID)
	if it == nil {
		return p, run, backlog.Item{}, fmt.Errorf("%w: %s has no item %s", ErrNotInReview, p.Name, itemID)
	}
	if status >= 0 && it.Status != status {
		return p, run, *it, fmt.Errorf("%w: %s %s is %s", ErrNotInReview, p.Name, itemID, it.Status)
	}
	return p, run, *it, nil
}

// Merge merges the run's branch into the main tree on the owner's click: the
// tree must be on the run's base branch and clean except BACKLOG.md (and the
// backlog archive). It creates a local --no-ff merge commit that includes the
// item's move to Done, removes the worktree and branch, and appends the run
// to the project's brain history note. On any git failure the merge is
// aborted and BACKLOG.md restored byte for byte.
//
// With Deps.Sync and Deps.Push (server role) it syncs main first and pushes
// it after the merge commit. When the push is rejected because main moved
// on Forgejo, the merge is undone, main synced and the merge done once more;
// if that push is rejected too, it is undone again and Merge returns
// ErrMainMoved with the item still In review. Any other push failure keeps
// the local merge (the sync loop pushes it later) and is a follow-up error.
func Merge(ctx context.Context, d Deps, projectID, itemID string) error {
	p, run, it, err := target(d, projectID, itemID, backlog.InReview, dispatch.StateReview)
	if err != nil {
		return err
	}
	if d.Sync != nil {
		if err := d.Sync(ctx, p); err != nil {
			return fmt.Errorf("review: sync with Forgejo before the merge: %w", err)
		}
	}
	env, err := dispatch.PushGuardEnv(ctx, os.Environ(), p.Path)
	if err != nil {
		return err
	}
	cur, err := dispatch.Git(ctx, env, p.Path, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || cur != run.BaseBranch {
		return fmt.Errorf("%w: on %q, run started from %q", ErrWrongBranch, cur, run.BaseBranch)
	}
	dirty, err := dirtyFiles(ctx, env, p.Path)
	if err != nil {
		return err
	}
	if len(dirty) > 0 {
		return fmt.Errorf("%w: %s", ErrDirtyTree, strings.Join(dirty, ", "))
	}
	tip, _ := dispatch.Git(ctx, env, p.Path, "rev-parse", "--verify", "refs/heads/"+run.Branch+"^{commit}")
	// Only the commit the gate passed on is merged (T-69: Baton's secret and TLS scans ran on it).
	ungated := false
	switch {
	case run.GatedSHA != "" && d.ExpectTip != "" && d.ExpectTip != run.GatedSHA:
		return fmt.Errorf("%w: judged at %s, the gate passed on %s", ErrBranchMoved, short(d.ExpectTip), short(run.GatedSHA))
	case run.GatedSHA != "":
		d.ExpectTip = run.GatedSHA
	case d.Ungated == "":
		return fmt.Errorf("%w (branch %s at %s)", ErrUngated, run.Branch, short(tip))
	case d.ExpectTip != "" && d.ExpectTip != d.Ungated:
		return fmt.Errorf("%w: judged at %s, confirmed %s", ErrBranchMoved, short(d.ExpectTip), short(d.Ungated))
	default:
		d.ExpectTip, ungated = d.Ungated, true
	}
	if tip != d.ExpectTip {
		return fmt.Errorf("%w: %s is at %s, judged at %s", ErrBranchMoved, run.Branch, short(tip), short(d.ExpectTip))
	}
	if d.Preflight != nil {
		if err := d.Preflight(ctx, p, run.BaseBranch); err != nil {
			return fmt.Errorf("review: not merged, the item stays In review: %w: %w", ErrPreflight, err)
		}
	}
	pushErr := mergeLocked(ctx, d, env, p, run, it)
	if errors.Is(pushErr, errPushMoved) {
		pushErr = remerge(ctx, d, env, p, run, it)
	}
	if pushErr != nil && !errors.Is(pushErr, errPushLater) {
		return pushErr
	}
	if d.OnMerged != nil {
		// HEAD is the merge commit when its second parent is the branch tip that was merged.
		if sha, err := dispatch.Git(ctx, env, p.Path, "rev-parse", "--verify", "HEAD"); err == nil && tip != "" {
			if second, err := dispatch.Git(ctx, env, p.Path, "rev-parse", "--verify", "HEAD^2"); err == nil && second == tip {
				d.OnMerged(sha)
			}
		}
	}

	now := d.now()
	_ = dispatch.SetRunState(d.DB, run.ID, dispatch.StateMerged, now)
	by := ""
	if d.Who != "" {
		by = " (by " + d.Who + ")"
	}
	if ungated {
		by += fmt.Sprintf(" (ungated commit %s, confirmed by the owner)", short(tip))
	}
	_ = events.Record(d.DB, "merged", p.ID, fmt.Sprintf("%s %s merged from %s%s", it.ID, it.Title, run.Branch, by))
	queueRemoteDelete(ctx, d, env, p, run.Branch, gitsync.BranchMerged, run.BaseBranch)
	var follow []error
	if pushErr != nil {
		follow = append(follow, pushErr)
	}
	if err := removeWorktree(ctx, d, env, p, run, false); err != nil {
		follow = append(follow, err)
	}
	if err := appendHistory(d, p, it, run); err != nil {
		follow = append(follow, err)
	}
	if len(follow) > 0 {
		return fmt.Errorf("%w: %w", ErrFollowUp, errors.Join(follow...))
	}
	return nil
}

// errPushLater: the merge is committed, but Deps.Push failed for another
// reason than a moved main; the sync loop pushes it later.
var errPushLater = errors.New("review: merged locally, push to Forgejo failed (retried by the sync loop)")

// remerge runs after a push was rejected and the merge undone: sync, merge
// and push once more. A second rejection is ErrMainMoved.
func remerge(ctx context.Context, d Deps, env []string, p projects.Project, run dispatch.Run, it backlog.Item) error {
	if d.Sync != nil {
		if err := d.Sync(ctx, p); err != nil {
			return fmt.Errorf("%w: sync: %w", ErrMainMoved, err)
		}
	}
	err := mergeLocked(ctx, d, env, p, run, it)
	switch {
	case errors.Is(err, errPushMoved):
		return fmt.Errorf("%w (twice)", ErrMainMoved)
	case err != nil && !errors.Is(err, errPushLater):
		return fmt.Errorf("%w: %w", ErrMainMoved, err)
	}
	return err
}

// mergeLocked merges the run's branch with the item's move to Done in one
// commit and, with Deps.Push, pushes it. It holds the BACKLOG.md lock from
// saving the bookkeeping files to restoring them (also across the push and
// its undo), so a rollback cannot wipe a backlog write (dispatcher, MCP, UI)
// that landed in between.
func mergeLocked(ctx context.Context, d Deps, env []string, p projects.Project, run dispatch.Run, it backlog.Item) error {
	// The identity of the merge and its commit comes from the repo or the
	// config, never from git's guess (a server has no global git config).
	id, err := gitident.Resolve(ctx, d.Cfg.Git, p.Path)
	if err != nil {
		return fmt.Errorf("review: %w", err)
	}
	idArgs := id.Args()
	held, release, err := backlog.OpenStore(p.Path).Hold()
	if err != nil {
		return err
	}
	defer release()
	saved := saveFiles(p.Path, bookkeeping)
	plain := map[string]bool{} // a project may have a linked docs directory of its own
	for _, f := range bookkeeping {
		plain[f] = plainFile(p.Path, f) == nil
	}
	pre, err := dispatch.Git(ctx, env, p.Path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	rollback := func() {
		if _, err := dispatch.Git(context.Background(), env, p.Path, "merge", "--abort"); err != nil {
			slog.Error("review: merge not undone, the project needs a look", "project", p.Name, "err", err)
		}
		if err := saved.restore(); err != nil {
			slog.Error("review: backlog files not restored", "project", p.Name, "err", err)
		}
	}
	// Marks the merge as Baton's: if this process dies before the commit,
	// the server's sync loop aborts the leftover merge (gitsync.OpMarker).
	unmark, err := gitsync.MarkOperation(ctx, p.Path, "merge")
	if err != nil {
		return err
	}
	defer unmark()

	mergeRef := "refs/heads/" + run.Branch
	if d.ExpectTip != "" {
		mergeRef = d.ExpectTip // exactly the commit that was judged
	}
	if _, err := dispatch.Git(ctx, env, p.Path, append(slices.Clone(idArgs), "merge", "--no-ff", "--no-commit", mergeRef)...); err != nil {
		conflicted, _ := dispatch.Git(context.Background(), env, p.Path, "diff", "--name-only", "--diff-filter=U")
		rollback()
		if conflicted != "" {
			return fmt.Errorf("%w: %s", ErrMergeConflict, strings.ReplaceAll(conflicted, "\n", ", "))
		}
		return fmt.Errorf("%w: %w", ErrMergeFailed, err)
	}
	if d.VerifyStaged != nil {
		if err := d.VerifyStaged(ctx, p.Path); err != nil {
			rollback()
			return fmt.Errorf("%w: %w", ErrStagedCheck, err)
		}
	}
	// The backlog is Baton's and the owner's: whatever the branch did to it is dropped. An agent could
	// otherwise put a line into an item that later runs read as the owner's comment (T-93). The links
	// are refused while index and tree still agree, so the rollback undoes the whole merge; the index
	// goes back to HEAD's version first for the same reason.
	for _, f := range bookkeeping {
		if !plain[f] {
			continue
		}
		if err := plainFile(p.Path, f); err != nil {
			rollback()
			return fmt.Errorf("%w: %w", ErrMergeFailed, err)
		}
	}
	for _, f := range bookkeeping {
		if !plain[f] {
			continue
		}
		if _, err := dispatch.Git(ctx, env, p.Path, "reset", "-q", "--", f); err != nil {
			rollback()
			return fmt.Errorf("%w: %w", ErrMergeFailed, err)
		}
	}
	if err := saved.restore(); err != nil {
		rollback()
		return fmt.Errorf("%w: %w", ErrMergeFailed, err)
	}
	evidence := fmt.Sprintf("merged %s (%s)", run.Branch, d.now().Format(time.DateOnly))
	if err := moveItem(d.DB, held, p, it.ID, backlog.InReview, backlog.Done, map[string]string{backlog.KeyEvidence: evidence}); err != nil {
		rollback()
		return fmt.Errorf("review: backlog: %w", err)
	}
	for _, f := range bookkeeping {
		if _, err := os.Stat(filepath.Join(p.Path, f)); err == nil {
			if _, err := dispatch.Git(ctx, env, p.Path, "add", "--", f); err != nil {
				rollback()
				return fmt.Errorf("%w: %w", ErrCommitFailed, err)
			}
		}
	}
	subject := fmt.Sprintf("Merge %s %s (baton)", it.ID, it.Title)
	if _, err := dispatch.Git(ctx, env, p.Path, append(slices.Clone(idArgs), "commit", "-q", "-m", subject, "-m", MergeTrailer)...); err != nil {
		rollback()
		return fmt.Errorf("%w: %w", ErrCommitFailed, err)
	}
	if d.Push == nil {
		return nil
	}
	perr := d.Push(ctx, p, run.BaseBranch)
	moved, gone := errors.Is(perr, gitsync.ErrMoved), errors.Is(perr, gitsync.ErrBaseGone)
	switch {
	case perr == nil:
		return nil
	case !moved && !gone:
		return fmt.Errorf("%w: %w", errPushLater, perr)
	}
	// Main moved on Forgejo, or its base branch vanished: undo the merge commit, keep everything else.
	if _, err := dispatch.Git(context.Background(), env, p.Path, "reset", "-q", "--hard", pre); err != nil {
		return fmt.Errorf("review: push rejected (%w) and undoing the local merge failed: %w", perr, err)
	}
	if err := saved.restore(); err != nil {
		return fmt.Errorf("review: push rejected (%w) and restoring the backlog failed: %w", perr, err)
	}
	if gone {
		// Not "push later": there is nothing to push to. The item stays In review with the reason.
		return fmt.Errorf("review: not merged, the base branch is gone from Forgejo and the item stays In review: %w", perr)
	}
	return fmt.Errorf("%w: %w", errPushMoved, perr)
}

// SendBack returns the item to Ready with the owner's feedback; the next run
// continues on the same branch and worktree.
func SendBack(_ context.Context, d Deps, projectID, itemID, feedback string) error {
	feedback = strings.Join(strings.Fields(feedback), " ")
	if feedback == "" {
		return errors.New("review: feedback is required")
	}
	p, run, it, err := target(d, projectID, itemID, backlog.InReview, dispatch.StateReview)
	if err != nil {
		return err
	}
	// From In review only, under the backlog lock: a merge that finished meanwhile stays merged (a review on
	// Forgejo sends back without a click, T-77).
	if err := moveItem(d.DB, backlog.OpenStore(p.Path), p, it.ID, backlog.InReview, backlog.Ready, map[string]string{
		backlog.KeyFeedback: feedback, backlog.KeyRun: "", backlog.KeyBlocked: "",
	}); err != nil {
		return err
	}
	if err := dispatch.SetRunState(d.DB, run.ID, dispatch.StateSentBack, d.now()); err != nil {
		return err
	}
	_ = events.Record(d.DB, "run_sent_back", p.ID, fmt.Sprintf("%s %s sent back: %s", it.ID, it.Title, cut(feedback, 120)))
	return nil
}

// Discard deletes the worktrees and branches of all the item's runs and blocks the item with
// The owner's reason (never back to Ready, so it cannot loop). Runs in review
// and failed runs can be discarded.
func Discard(ctx context.Context, d Deps, projectID, itemID, reason string) error {
	reason = strings.Join(strings.Fields(reason), " ")
	if reason == "" {
		reason = "no reason given"
	}
	p, run, it, err := target(d, projectID, itemID, -1, dispatch.StateReview, dispatch.StateFailed)
	if err != nil {
		return err
	}
	if err := setItem(d.DB, p, it.ID, backlog.Blocked, map[string]string{
		backlog.KeyBlocked: "discarded by the owner: " + reason, backlog.KeyBranch: "", backlog.KeyRun: "", backlog.KeyFeedback: "",
	}); err != nil {
		return err
	}
	if err := dispatch.SetRunState(d.DB, run.ID, dispatch.StateDiscarded, d.now()); err != nil {
		return err
	}
	_ = events.Record(d.DB, "run_discarded", p.ID, fmt.Sprintf("%s %s discarded: %s", it.ID, it.Title, cut(reason, 120)))
	env, err := dispatch.PushGuardEnv(ctx, os.Environ(), p.Path)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrFollowUp, err)
	}
	branches, err := removeItemWorktrees(ctx, d, env, p, it.ID)
	for _, br := range branches {
		queueRemoteDelete(ctx, d, env, p, br, gitsync.BranchDiscarded, "")
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrFollowUp, err)
	}
	return nil
}

// queueRemoteDelete (server role) asks the sync loop to delete a run branch on Forgejo once it is
// merged or discarded (T-56). A failure to queue is logged: the branch only stays on Forgejo.
// The deletion is bound to the tip Forgejo has now (the remote-tracking ref), so a later run that reuses
// the branch name is left alone.
func queueRemoteDelete(ctx context.Context, d Deps, env []string, p projects.Project, branch, kind, base string) {
	if d.Cfg.Role != config.RoleServer || !strings.HasPrefix(branch, "baton/") {
		return
	}
	tip, err := dispatch.Git(ctx, env, p.Path, "rev-parse", "--verify", "--quiet", "refs/remotes/"+gitsync.Remote+"/"+branch)
	if err != nil || tip == "" {
		return // not on Forgejo as far as this clone knows: nothing to delete
	}
	if err := gitsync.QueueBranchDelete(d.DB, p.ID, branch, kind, base, strings.TrimSpace(tip), d.now()); err != nil {
		slog.Warn("review: remote branch not queued for deletion", "project", p.Name, "branch", branch, "err", err)
	}
}

// removeItemWorktrees removes every worktree and baton/ branch the item's
// runs left behind (failed runs keep theirs for inspection), and their rows.
func removeItemWorktrees(ctx context.Context, d Deps, env []string, p projects.Project, itemID string) ([]string, error) {
	paths, branches := map[string]bool{}, map[string]bool{}
	rows, err := d.DB.Query(`SELECT worktree, branch FROM runs WHERE project_id = ? AND item_id = ?
		UNION SELECT path, '' FROM worktrees WHERE project_id = ? AND item_id = ?`, p.ID, itemID, p.ID, itemID)
	if err != nil {
		return nil, fmt.Errorf("item worktrees: %w", err)
	}
	for rows.Next() {
		var wt, br string
		if err := rows.Scan(&wt, &br); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("item worktrees: %w", err)
		}
		if wt != "" {
			paths[wt] = true
		}
		if strings.HasPrefix(br, "baton/") {
			branches[br] = true
		}
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("item worktrees: %w", err)
	}
	var errs []error
	for _, wt := range slices.Sorted(maps.Keys(paths)) {
		if dispatch.AgentPath(d.Cfg, wt) {
			continue // a remote run's clone: the runner's, never git as Baton there
		}
		if _, err := os.Stat(wt); err == nil {
			if _, err := dispatch.Git(ctx, env, p.Path, "worktree", "remove", "--force", wt); err != nil {
				errs = append(errs, err)
			}
		}
	}
	_, _ = dispatch.Git(ctx, env, p.Path, "worktree", "prune")
	if _, err := d.DB.Exec(`DELETE FROM worktrees WHERE project_id = ? AND item_id = ?`, p.ID, itemID); err != nil {
		errs = append(errs, fmt.Errorf("worktree rows: %w", err))
	}
	for _, br := range slices.Sorted(maps.Keys(branches)) {
		if _, err := dispatch.Git(ctx, env, p.Path, "show-ref", "--verify", "--quiet", "refs/heads/"+br); err == nil {
			if _, err := dispatch.Git(ctx, env, p.Path, "branch", "-D", br); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return slices.Sorted(maps.Keys(branches)), errors.Join(errs...)
}

// removeWorktree removes the run's worktree, its row and the branch (-d
// after a merge, -D when discarding).
func removeWorktree(ctx context.Context, d Deps, env []string, p projects.Project, run dispatch.Run, force bool) error {
	var errs []error
	// A remote run (server role) has no worktree in Baton's repo; its path is
	// the runner's clone, where Baton never runs git.
	if _, err := os.Stat(run.Worktree); err == nil && !dispatch.AgentPath(d.Cfg, run.Worktree) {
		if _, err := dispatch.Git(ctx, env, p.Path, "worktree", "remove", "--force", run.Worktree); err != nil {
			errs = append(errs, err)
		}
	}
	_, _ = dispatch.Git(ctx, env, p.Path, "worktree", "prune")
	if _, err := d.DB.Exec(`DELETE FROM worktrees WHERE path = ?`, run.Worktree); err != nil {
		errs = append(errs, fmt.Errorf("worktree row: %w", err))
	}
	if _, err := dispatch.Git(ctx, env, p.Path, "show-ref", "--verify", "--quiet", "refs/heads/"+run.Branch); err == nil {
		flag := "-d"
		if force {
			flag = "-D"
		}
		if _, err := dispatch.Git(ctx, env, p.Path, "branch", flag, run.Branch); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// appendHistory adds the run to `## Agent runs` of the project note's
// sibling <Note>_History.md (created when missing), logs it with Vault.Log
// and records a brain write event (origin baton).
func appendHistory(d Deps, p projects.Project, it backlog.Item, run dispatch.Run) error {
	// A local install that never named a vault has no brain to write to, and a merge must not end
	// with a warning about it. A vault the owner named (or any other role) that is missing still
	// ends as ErrFollowUp.
	if d.Cfg.VaultOptional() {
		if _, err := os.Stat(d.Vault.Root); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
	}
	date := d.now().Format(time.DateOnly)
	usd := fmt.Sprintf("$%.2f", run.USD)
	line := fmt.Sprintf("- %s %s %s: %s (%s, %s)", date, it.ID, it.Title, firstLine(run.Summary), usd, run.Branch)
	var links []string
	var errs []error
	if p.BrainNote != "" {
		hist := strings.TrimSuffix(p.BrainNote, ".md") + "_History.md"
		err := d.Vault.AppendSection(hist, "Agent runs", line)
		if errors.Is(err, fs.ErrNotExist) {
			title := strings.TrimSuffix(filepath.Base(p.BrainNote), ".md") + " History"
			err = d.Vault.Create(hist, title, []string{"history"}, "## Agent runs\n\n"+line)
			if errors.Is(err, brain.ErrExists) {
				err = d.Vault.AppendSection(hist, "Agent runs", line)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("history note: %w", err))
		} else {
			links = append(links, hist)
			_, _ = d.DB.Exec(`INSERT INTO brain_events (ts, tool, session, project_id, op, target, origin) VALUES (?,?,?,?,?,?,?)`,
				d.now().UnixMilli(), "baton", "", p.ID, "write", hist, "baton")
		}
	}
	if err := d.Vault.Log(fmt.Sprintf("merged agent run %s: %s %s %s (%s)", run.ID, p.Name, it.ID, it.Title, usd), links...); err != nil {
		errs = append(errs, fmt.Errorf("brain log: %w", err))
	}
	return errors.Join(errs...)
}

func firstLine(s string) string {
	for l := range strings.SplitSeq(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return cut(l, 200)
		}
	}
	return "no summary"
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.TrimSpace(s[:n])
}

// dirtyFiles lists changed and untracked files of the main tree, except the
// backlog bookkeeping files.
func dirtyFiles(ctx context.Context, env []string, root string) ([]string, error) {
	out, err := dispatch.GitRaw(ctx, env, root, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return nil, err
	}
	var files []string
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		e := fields[i]
		if len(e) < 4 {
			continue
		}
		if e[0] == 'R' || e[0] == 'C' {
			i++ // the next field is the rename/copy source
		}
		if f := e[3:]; !slices.Contains(bookkeeping, f) {
			files = append(files, f)
		}
	}
	return files, nil
}

// savedFiles holds file bytes to restore after a failed merge.
type savedFiles struct {
	root  string
	files map[string][]byte // nil value: the file did not exist
	modes map[string]fs.FileMode
}

func saveFiles(root string, names []string) savedFiles {
	s := savedFiles{root: root, files: map[string][]byte{}, modes: map[string]fs.FileMode{}}
	for _, n := range names {
		p := filepath.Join(root, n)
		b, err := os.ReadFile(p)
		if err != nil {
			s.files[n] = nil
			continue
		}
		s.files[n] = b
		if fi, err := os.Stat(p); err == nil {
			s.modes[n] = fi.Mode().Perm()
		}
	}
	return s
}

// restore writes the files back, each on its own and never through a symlink: a branch may have put
// one in their place.
func (s savedFiles) restore() error {
	var errs []error
	for n, b := range s.files {
		p := filepath.Join(s.root, n)
		if err := plainFile(s.root, n); err != nil {
			if b != nil { // a file that was not there needs nothing written or deleted
				errs = append(errs, err)
			}
			continue
		}
		if b == nil {
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		mode := s.modes[n]
		if mode == 0 {
			mode = 0o644
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, os.WriteFile(p, b, mode))
	}
	return errors.Join(errs...)
}

// plainFile refuses a path that is not a regular file in a real directory (absent is fine): writing
// it would land somewhere else.
func plainFile(root, name string) error {
	if dir := filepath.Dir(name); dir != "." {
		fi, err := os.Lstat(filepath.Join(root, dir))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return err
		case !fi.IsDir():
			return fmt.Errorf("%s is not a directory", dir)
		}
	}
	fi, err := os.Lstat(filepath.Join(root, name))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !fi.Mode().IsRegular():
		return fmt.Errorf("%s is not a regular file", name)
	}
	return nil
}

// setItem moves an item and sets notes ("" removes) in one backlog write.
func setItem(db *state.DB, p projects.Project, id string, to backlog.Status, notes map[string]string) error {
	return moveItem(db, backlog.OpenStore(p.Path), p, id, -1, to, notes)
}

// moveItem is setItem on store; from >= 0 requires the item to be in from.
func moveItem(db *state.DB, store *backlog.Store, p projects.Project, id string, from, to backlog.Status, notes map[string]string) error {
	var title string
	err := store.Update(func(doc *backlog.Document) error {
		cur := doc.Find(id)
		if cur == nil {
			return fmt.Errorf("%s: no item %s", p.Name, id)
		}
		if from >= 0 && cur.Status != from {
			return fmt.Errorf("%w: %s %s is %s", ErrNotInReview, p.Name, id, cur.Status)
		}
		if err := doc.Move(id, to); err != nil {
			return err
		}
		for _, k := range []string{backlog.KeyEvidence, backlog.KeyBlocked, backlog.KeyBranch, backlog.KeyRun, backlog.KeyFeedback} {
			if v, ok := notes[k]; ok {
				if err := doc.SetNote(id, k, v); err != nil {
					return err
				}
			}
		}
		title = doc.Find(id).Title
		return nil
	})
	if err != nil {
		return err
	}
	_ = events.Record(db, "item_moved", p.ID, fmt.Sprintf("%s %s -> %s", id, title, to.Title()))
	return nil
}

// short is the first 10 characters of a sha.
func short(sha string) string { return sha[:min(10, len(sha))] }
