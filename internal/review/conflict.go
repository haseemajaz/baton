package review

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"baton/internal/dispatch"
)

// conflictBound bounds one conflict check.
const conflictBound = 20 * time.Second

// Conflicts reports whether merging branch into base would conflict, without touching the working
// tree or any ref (git merge-tree --write-tree only writes objects). The review queue uses it to
// offer "Rebase via agent" on a stale branch (T-73).
func Conflicts(ctx context.Context, root, base, branch string) (bool, error) {
	if base == "" || branch == "" || strings.HasPrefix(base, "-") || strings.HasPrefix(branch, "-") {
		return false, errors.New("review: conflict check needs a base and a branch")
	}
	ctx, cancel := context.WithTimeout(ctx, conflictBound)
	defer cancel()
	env, err := dispatch.PushGuardEnv(ctx, os.Environ(), root)
	if err != nil {
		return false, err
	}
	// merge-tree exits 1 for a conflict and for a ref it cannot read alike: make sure both exist first.
	for _, ref := range []string{base, branch} {
		v := exec.CommandContext(ctx, "git", "-C", root, "rev-parse", "--verify", "--quiet", "refs/heads/"+ref+"^{commit}")
		v.Env = env
		if err := v.Run(); err != nil {
			return false, fmt.Errorf("review: no branch %q", ref)
		}
	}
	cmd := exec.CommandContext(ctx, "git", "-C", root, "merge-tree", "--write-tree", "--name-only", "--no-messages", "refs/heads/"+base, "refs/heads/"+branch)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return false, nil
	case errors.As(err, &ee) && ee.ExitCode() == 1:
		return true, nil
	}
	return false, fmt.Errorf("review: git merge-tree: %w: %s", err, strings.TrimSpace(string(out)))
}

// Tips returns the commits the base branch and the run branch point at (refs/heads only).
func Tips(ctx context.Context, root, base, branch string) (baseTip, branchTip string, err error) {
	if base == "" || branch == "" || strings.HasPrefix(base, "-") || strings.HasPrefix(branch, "-") {
		return "", "", errors.New("review: tips need a base and a branch")
	}
	ctx, cancel := context.WithTimeout(ctx, conflictBound)
	defer cancel()
	env, err := dispatch.PushGuardEnv(ctx, os.Environ(), root)
	if err != nil {
		return "", "", err
	}
	var tips [2]string
	for i, ref := range []string{base, branch} {
		out, err := dispatch.Git(ctx, env, root, "rev-parse", "--verify", "--end-of-options", "refs/heads/"+ref+"^{commit}")
		if err != nil {
			return "", "", fmt.Errorf("review: no branch %q: %w", ref, err)
		}
		tips[i] = out
	}
	return tips[0], tips[1], nil
}

// RebaseFeedback is what "Rebase via agent" sends the run back with: the agent brings the branch up to
// date with its base and resolves the conflicts; the normal gate and review follow.
const RebaseFeedback = "This branch is stale: its base branch moved on and the merge may conflict. " +
	"Merge the base branch into this branch (git merge, never rebase or force: the history stays), " +
	"resolve every conflict keeping the intent of both sides, run the project's checks, and commit. " +
	"Change nothing else."
