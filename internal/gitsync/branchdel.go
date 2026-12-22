package gitsync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/state"
)

// Remote agent branches (T-56): a run branch is pushed to Forgejo after the run (PushBranch) so the work
// is safe off the VM. Once the work is merged or discarded the branch is only clutter, so Merge and
// Discard queue its deletion (QueueBranchDelete) and the sync loop deletes it with a plain
// `git push forgejo --delete refs/heads/baton/...` (ProcessBranchDeletes): that run branch only, never
// the base or another branch. A failure is logged and retried at the next round; it never fails a merge.

// Kinds of a queued deletion.
const (
	// BranchMerged: delete once Forgejo's base branch contains the branch tip (the merge is pushed).
	BranchMerged = "merged"
	// BranchDiscarded: delete at once; the work was thrown away on purpose.
	BranchDiscarded = "discarded"
)

// branchDeleteMaxAge drops a queued deletion that could not be done for this long (the branch stays
// on Forgejo; the event says so).
const branchDeleteMaxAge = 30 * 24 * time.Hour

// validAgentBranch reports whether name is a baton/ run branch this package may delete.
func validAgentBranch(name string) bool {
	if !strings.HasPrefix(name, "baton/") || len(name) <= len("baton/") || len(name) > 200 {
		return false
	}
	if strings.ContainsAny(name, ": +^~*?[\\ \t\n") || strings.Contains(name, "..") || strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".lock") {
		return false
	}
	return true
}

// QueueBranchDelete records that the run branch of a project should be removed from Forgejo. base is the
// branch the run merged into (kind BranchMerged); tip is the commit Forgejo had for the branch (its
// remote-tracking ref): the deletion is done only while Forgejo still has that commit, so a later run
// that reused the branch name is never deleted. A name that is not a baton/ branch is refused.
func QueueBranchDelete(db *state.DB, projectID, branch, kind, base, tip string, now time.Time) error {
	if !validAgentBranch(branch) {
		return fmt.Errorf("gitsync: %q is not an agent branch", branch)
	}
	if kind != BranchMerged && kind != BranchDiscarded {
		return fmt.Errorf("gitsync: unknown branch deletion kind %q", kind)
	}
	if kind == BranchMerged && base == "" {
		return errors.New("gitsync: a merged branch needs its base branch")
	}
	if len(tip) < 7 || strings.ContainsAny(tip, " \t\n:") {
		return fmt.Errorf("gitsync: %q: no Forgejo tip to delete", branch)
	}
	_, err := db.Exec(`INSERT INTO remote_branch_deletes(project_id, branch, kind, base_branch, tip, created, attempts, last_error)
		VALUES(?, ?, ?, ?, ?, ?, 0, '')
		ON CONFLICT(project_id, branch) DO UPDATE SET kind = excluded.kind, base_branch = excluded.base_branch, tip = excluded.tip`,
		projectID, branch, kind, base, tip, now.Unix())
	return err
}

// PendingBranchDeletes is the number of queued deletions (all projects).
func PendingBranchDeletes(db *state.DB) int {
	var n int
	_ = db.QueryRow(`SELECT count(*) FROM remote_branch_deletes`).Scan(&n)
	return n
}

type branchDelete struct {
	branch, kind, base, tip string
	created                 int64
	attempts                int
}

// ProcessBranchDeletes carries out the queued deletions of p (call it after a sync, so the
// remote-tracking refs are fresh). It returns the errors of the deletions that failed; they stay queued.
func (s *Syncer) ProcessBranchDeletes(ctx context.Context, p projects.Project) error {
	rows, err := s.DB.Query(`SELECT branch, kind, base_branch, tip, created, attempts FROM remote_branch_deletes WHERE project_id = ? ORDER BY created`, p.ID)
	if err != nil {
		return fmt.Errorf("gitsync: queued branch deletions: %w", err)
	}
	var todo []branchDelete
	for rows.Next() {
		var b branchDelete
		if err := rows.Scan(&b.branch, &b.kind, &b.base, &b.tip, &b.created, &b.attempts); err != nil {
			_ = rows.Close()
			return fmt.Errorf("gitsync: queued branch deletions: %w", err)
		}
		todo = append(todo, b)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("gitsync: queued branch deletions: %w", err)
	}
	var errs []error
	for _, b := range todo {
		if ctx.Err() != nil {
			break
		}
		done, err := s.deleteRemoteBranch(ctx, p, b)
		switch {
		case err != nil:
			errs = append(errs, err)
			s.noteDeleteFailure(p, b, err)
		case done:
			_, _ = s.DB.Exec(`DELETE FROM remote_branch_deletes WHERE project_id = ? AND branch = ?`, p.ID, b.branch)
		case s.now().Sub(time.Unix(b.created, 0)) > branchDeleteMaxAge:
			_, _ = s.DB.Exec(`DELETE FROM remote_branch_deletes WHERE project_id = ? AND branch = ?`, p.ID, b.branch)
			_ = events.Record(s.DB, "branch_delete", p.ID, fmt.Sprintf("%s: gave up deleting %s on Forgejo (its work is not in %s there); it stays", p.Name, b.branch, b.base))
		}
	}
	return errors.Join(errs...)
}

// deleteRemoteBranch deletes one queued branch. done is false when it must wait (a merged branch whose
// merge Forgejo's base does not contain yet); true when the branch is gone from Forgejo.
func (s *Syncer) deleteRemoteBranch(ctx context.Context, p projects.Project, b branchDelete) (done bool, err error) {
	if !validAgentBranch(b.branch) {
		return true, nil // never delete anything else; the row is dropped
	}
	tracking := "refs/remotes/" + Remote + "/" + b.branch
	cur, err := s.git(ctx, p.Path, "rev-parse", "--verify", "--quiet", tracking)
	if err != nil {
		return true, nil // not on Forgejo (any more): nothing to delete
	}
	if strings.TrimSpace(cur) != b.tip {
		return true, nil // the branch moved since: a later run reused the name, so it is not ours to delete
	}
	if n := s.runsUsing(p.ID, b.branch); n > 0 {
		return false, nil // a run of the same name is live again: wait (the tip check drops the row once it pushes)
	}
	if b.kind == BranchMerged {
		base := "refs/remotes/" + Remote + "/" + b.base
		if _, err := s.git(ctx, p.Path, "merge-base", "--is-ancestor", tracking, base); err != nil {
			return false, nil // the merge is not on Forgejo's base yet: wait
		}
	}
	if _, err := s.git(ctx, p.Path, "push", "--quiet", "--force-with-lease=refs/heads/"+b.branch+":"+b.tip, Remote, "--delete", "refs/heads/"+b.branch); err != nil {
		return false, fmt.Errorf("gitsync: delete %s on Forgejo: %w", b.branch, err)
	}
	_, _ = s.git(ctx, p.Path, "update-ref", "-d", tracking)
	_ = events.Record(s.DB, "branch_delete", p.ID, fmt.Sprintf("%s: %s deleted on Forgejo (%s)", p.Name, b.branch, b.kind))
	return true, nil
}

// runsUsing counts the runs of the project that are running or in review on the branch.
func (s *Syncer) runsUsing(projectID, branch string) int {
	var n int
	if err := s.DB.QueryRow(`SELECT count(*) FROM runs WHERE project_id = ? AND branch = ? AND state IN ('running', 'review')`, projectID, branch).Scan(&n); err != nil {
		return 1 // cannot tell: wait
	}
	return n
}

func (s *Syncer) noteDeleteFailure(p projects.Project, b branchDelete, err error) {
	_, _ = s.DB.Exec(`UPDATE remote_branch_deletes SET attempts = attempts + 1, last_error = ? WHERE project_id = ? AND branch = ?`,
		cut(err.Error(), 300), p.ID, b.branch)
	if b.attempts == 0 || b.attempts%20 == 19 {
		_ = events.Record(s.DB, "branch_delete", p.ID, fmt.Sprintf("%s: %s not deleted on Forgejo yet (attempt %d): %s", p.Name, b.branch, b.attempts+1, cut(err.Error(), 200)))
	}
}
