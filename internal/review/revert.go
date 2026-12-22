package review

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/gitident"
	"baton/internal/gitsync"
	"baton/internal/projects"
)

// Errors of Revert. None of them leaves a change behind.
var (
	// ErrNotRevertable: the commit is not a Baton merge on the current branch's first-parent line.
	ErrNotRevertable = errors.New("review: that is not a merge Baton made on this branch")
	// ErrAlreadyReverted: a revert of that merge is already on the branch.
	ErrAlreadyReverted = errors.New("review: that merge is already reverted")
	// ErrRevertConflict: later commits touch the same lines; the revert was aborted, nothing changed.
	ErrRevertConflict = errors.New("review: later commits conflict with the revert; aborted, nothing changed (revert it by hand)")
)

var shaRE = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// Revert undoes a merge Baton made (the Merge button's or the autopilot's) with a revert commit on
// the branch the merge went into: sync, check that the commit is a Baton merge on the first-parent
// line of the checked-out branch and not reverted yet, `git revert -m 1`, push (never forced). It
// holds the BACKLOG.md lock like Merge, because the revert also puts the item's line back. When
// the revert conflicts with later commits it is aborted and nothing changes; when the push is
// rejected because the branch moved on Forgejo it is undone (ErrMainMoved) and can be retried.
// The audit event "reverted" names who.
func Revert(ctx context.Context, d Deps, projectID, sha string) error {
	sha = strings.ToLower(strings.TrimSpace(sha))
	if !shaRE.MatchString(sha) {
		return fmt.Errorf("%w: not a commit id", ErrNotRevertable)
	}
	p, err := projects.Get(d.DB, projectID)
	if err != nil {
		return err
	}
	if d.Sync != nil {
		if err := d.Sync(ctx, p); err != nil {
			return fmt.Errorf("review: sync with Forgejo before the revert: %w", err)
		}
	}
	env, err := dispatch.PushGuardEnv(ctx, os.Environ(), p.Path)
	if err != nil {
		return err
	}
	branch, err := dispatch.Git(ctx, env, p.Path, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || branch == "" {
		return fmt.Errorf("%w: the main working tree is not on a branch", ErrWrongBranch)
	}
	// Only the project's base branch is reverted on, and only while it can be pushed: nothing has
	// changed when either refuses.
	if d.ProjectBase != nil {
		if base := d.ProjectBase(ctx, p); base == "" || branch != base {
			return fmt.Errorf("%w: on %q, the project's base branch is %q", ErrWrongBranch, branch, base)
		}
	}
	if d.Preflight != nil {
		if err := d.Preflight(ctx, p, branch); err != nil {
			return fmt.Errorf("review: not reverted: %w: %w", ErrPreflight, err)
		}
	}
	dirty, err := dirtyFiles(ctx, env, p.Path)
	if err != nil {
		return err
	}
	if len(dirty) > 0 {
		return fmt.Errorf("%w: %s", ErrDirtyTree, strings.Join(dirty, ", "))
	}
	full, err := dispatch.Git(ctx, env, p.Path, "rev-parse", "--verify", "--quiet", sha+"^{commit}")
	if err != nil || full == "" {
		return fmt.Errorf("%w: unknown commit", ErrNotRevertable)
	}
	// It must be a Baton merge (two parents, Baton's subject and trailer) on the first-parent line.
	parents, _ := dispatch.Git(ctx, env, p.Path, "log", "-1", "--format=%P", full)
	msg, _ := dispatch.Git(ctx, env, p.Path, "log", "-1", "--format=%B", full)
	first, _ := dispatch.Git(ctx, env, p.Path, "rev-list", "--first-parent", "HEAD")
	subject, _, _ := strings.Cut(msg, "\n")
	if len(strings.Fields(parents)) != 2 || !strings.HasPrefix(subject, "Merge ") || !strings.HasSuffix(subject, " (baton)") ||
		!strings.Contains(msg, MergeTrailer) || !slices.Contains(strings.Fields(first), full) {
		return ErrNotRevertable
	}
	if done, _ := dispatch.Git(ctx, env, p.Path, "log", "-1", "--format=%H", "--fixed-strings", "--grep", "This reverts commit "+full, "HEAD"); done != "" {
		return ErrAlreadyReverted
	}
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
	pre, err := dispatch.Git(ctx, env, p.Path, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	abort := func() {
		_, _ = dispatch.Git(context.Background(), env, p.Path, "revert", "--abort")
		_, _ = dispatch.Git(context.Background(), env, p.Path, "reset", "-q", "--hard", pre)
		if err := saved.restore(); err != nil {
			slog.Error("review: backlog files not restored", "project", p.Name, "err", err)
		}
	}
	unmark, err := gitsync.MarkOperation(ctx, p.Path, "revert")
	if err != nil {
		return err
	}
	defer unmark()
	if _, err := dispatch.Git(ctx, env, p.Path, append(slices.Clone(idArgs), "revert", "-m", "1", "--no-commit", full)...); err != nil {
		conflicted, _ := dispatch.Git(context.Background(), env, p.Path, "diff", "--name-only", "--diff-filter=U")
		files := strings.Fields(conflicted)
		// Reverting a merge that is not the newest conflicts on the backlog, which every later merge
		// moved on: those files are Baton's own bookkeeping, so HEAD's version stands (putBack then
		// edits it). A conflict in anything else is a real one.
		if len(files) == 0 || !onlyBookkeeping(files) {
			abort()
			if conflicted != "" {
				return fmt.Errorf("%w: %s", ErrRevertConflict, strings.ReplaceAll(conflicted, "\n", ", "))
			}
			return fmt.Errorf("%w: %w", ErrCommitFailed, err)
		}
		for _, f := range files {
			if _, err := dispatch.Git(ctx, env, p.Path, "checkout", "HEAD", "--", f); err != nil {
				abort()
				return fmt.Errorf("%w: %w", ErrCommitFailed, err)
			}
		}
	}
	title := strings.TrimSuffix(strings.TrimPrefix(subject, "Merge "), " (baton)")
	// The revert puts the line back as the repository had it before the merge. Whatever that was,
	// the item is to be done again: Ready, with no branch, run or evidence of the undone work.
	itemID, _, _ := strings.Cut(title, " ")
	by := d.Who
	if by == "" {
		by = d.Cfg.OwnerName()
	}
	if err := putBack(d, held, p, itemID, by); err != nil {
		abort()
		return fmt.Errorf("%w: %w", ErrCommitFailed, err)
	}
	for _, f := range bookkeeping {
		if _, err := os.Stat(filepath.Join(p.Path, f)); err == nil {
			if _, err := dispatch.Git(ctx, env, p.Path, "add", "--", f); err != nil {
				abort()
				return fmt.Errorf("%w: %w", ErrCommitFailed, err)
			}
		}
	}
	commit := append(slices.Clone(idArgs), "commit", "-q", "-m", fmt.Sprintf("Revert merge %s (baton)", title),
		"-m", fmt.Sprintf("This reverts commit %s.\n\nReverted by %s.", full, by), "-m", MergeTrailer)
	if _, err := dispatch.Git(ctx, env, p.Path, commit...); err != nil {
		abort()
		return fmt.Errorf("%w: %w", ErrCommitFailed, err)
	}
	if d.Push != nil {
		perr := d.Push(ctx, p, branch)
		switch {
		case perr == nil:
		case errors.Is(perr, gitsync.ErrMoved):
			if _, err := dispatch.Git(context.Background(), env, p.Path, "reset", "-q", "--hard", pre); err != nil {
				return fmt.Errorf("review: push rejected (%w) and undoing the local revert failed: %w", perr, err)
			}
			if err := saved.restore(); err != nil {
				return fmt.Errorf("review: push rejected (%w) and restoring the backlog failed: %w", perr, err)
			}
			return fmt.Errorf("%w: %w", ErrMainMoved, perr)
		default:
			_ = events.Record(d.DB, "reverted", p.ID, fmt.Sprintf("reverted %s %s by %s (not pushed yet: %v)", full[:10], title, by, perr))
			return fmt.Errorf("%w: %w", ErrFollowUp, fmt.Errorf("%w: %w", errPushLater, perr))
		}
	}
	discardMergedRun(d, p, itemID)
	_ = events.Record(d.DB, "reverted", p.ID, fmt.Sprintf("reverted merge %s %s by %s on %s", full[:10], title, by, branch))
	return nil
}

// onlyBookkeeping reports whether every file is one of Baton's own bookkeeping files.
func onlyBookkeeping(files []string) bool {
	for _, f := range files {
		if !slices.Contains(bookkeeping, f) {
			return false
		}
	}
	return true
}

// putBack puts the reverted item back to Ready, held (#held: the dispatcher and the autopilot do
// not start it again on their own; the owner decides after seeing why it was reverted), with a note of
// who reverted it, and clears the notes of the undone run. An item Blocked on purpose stays; a
// missing item is not an error: the revert stands on its own.
func putBack(d Deps, held *backlog.Store, p projects.Project, itemID, by string) error {
	doc, err := held.Load()
	if err != nil {
		return err
	}
	cur := doc.Find(itemID)
	if cur == nil || cur.Status == backlog.Blocked {
		return nil
	}
	note := "Reverted by " + by + ": the earlier merge of this task was undone. Find out why before running it again."
	if cur.Status != backlog.Ready {
		if err := moveItem(d.DB, held, p, itemID, -1, backlog.Ready, map[string]string{
			backlog.KeyEvidence: "", backlog.KeyBranch: "", backlog.KeyRun: "", backlog.KeyFeedback: note, backlog.KeyBlocked: "",
		}); err != nil {
			return err
		}
	}
	return held.Update(func(doc *backlog.Document) error {
		if err := doc.AddTag(itemID, backlog.TagHeld); err != nil {
			return err
		}
		return doc.SetNote(itemID, backlog.KeyFeedback, note)
	})
}

// discardMergedRun marks the item's merged run as discarded, so the task can run afresh.
func discardMergedRun(d Deps, p projects.Project, itemID string) {
	if run, err := dispatch.GetRun(d.DB, p.ID, itemID); err == nil && run.State == dispatch.StateMerged {
		_ = dispatch.SetRunState(d.DB, run.ID, dispatch.StateDiscarded, d.now())
	}
}
