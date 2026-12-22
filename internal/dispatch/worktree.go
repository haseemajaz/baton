package dispatch

import (
	"baton/internal/gitenv"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

// GitTimeout bounds one git command started by the dispatcher or review.
const GitTimeout = 5 * time.Minute

// Git runs git in dir with env (nil = inherit) and returns trimmed stdout.
// The error carries stderr.
func Git(ctx context.Context, env []string, dir string, args ...string) (string, error) {
	out, err := GitRaw(ctx, env, dir, args...)
	return strings.TrimSpace(out), err
}

// GitRaw is Git without trimming the output (porcelain formats). Git here
// is local only (merge, commit, worktree): it runs to its end even when ctx
// is cancelled, so a serve shutdown never leaves a half-done merge or
// commit; GitTimeout bounds it (SIGTERM, then SIGKILL after a grace).
func GitRaw(ctx context.Context, env []string, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), GitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	if env == nil {
		env = gitenv.Environ()
	} else {
		env = gitenv.Clean(env)
	}
	cmd.Env = env
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// PushGuardEnv returns base with GIT_CONFIG_COUNT/KEY_n/VALUE_n entries that
// set remote.<name>.pushurl=disabled:// for every remote of repo, so no git
// process started with it can push. Existing GIT_CONFIG_* entries in base
// are kept and numbered first.
func PushGuardEnv(ctx context.Context, base []string, repo string) ([]string, error) {
	out, err := Git(ctx, base, repo, "remote")
	if err != nil {
		return nil, err
	}
	return PushGuard(base, strings.Fields(out)), nil
}

// PushGuard is PushGuardEnv for a known list of remotes (the server role's
// runner lists them with git run as the agent user).
func PushGuard(base []string, remotes []string) []string {
	n := 0
	env := make([]string, 0, len(base)+2*len(remotes)+1)
	for _, kv := range gitenv.Clean(base) {
		k, v, _ := strings.Cut(kv, "=")
		if k == "GIT_CONFIG_COUNT" {
			n, _ = strconv.Atoi(v)
			continue
		}
		env = append(env, kv)
	}
	for _, r := range remotes {
		env = append(env,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=remote.%s.pushurl", n, r),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=disabled://", n))
		n++
	}
	return append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(n))
}

// Slug is the branch slug of a title: lowercase letters and digits of its
// words joined by '-', at most 40 chars, "item" when empty.
func Slug(title string) string {
	words := strings.FieldsFunc(strings.ToLower(title), func(r rune) bool {
		return r > unicode.MaxASCII || (!unicode.IsLetter(r) && !unicode.IsDigit(r))
	})
	s := strings.Join(words, "-")
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	if s == "" {
		return "item"
	}
	return s
}

// branchExists reports whether refs/heads/<branch> exists in repo.
func branchExists(ctx context.Context, repo, branch string) bool {
	_, err := Git(ctx, nil, repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

// pickBranch returns the first free branch name baton/<ID>-<slug>[-n] and
// worktree dir <wtRoot>/<ID>[-n] (neither may exist).
func pickBranch(ctx context.Context, repo, wtRoot, itemID, title string) (branch, path string) {
	base := "baton/" + itemID + "-" + Slug(title)
	for n := 1; ; n++ {
		branch, path = base, filepath.Join(wtRoot, itemID)
		if n > 1 {
			branch += "-" + strconv.Itoa(n)
			path += "-" + strconv.Itoa(n)
		}
		if branchExists(ctx, repo, branch) {
			continue
		}
		if _, err := os.Lstat(path); err == nil {
			continue
		}
		return branch, path
	}
}

// gitDir returns the git directory of a main working tree (.git dir, or the
// gitdir a .git file points to).
func gitDir(root string) (string, error) {
	p := filepath.Join(root, ".git")
	fi, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if fi.IsDir() {
		return p, nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	d, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
	if !ok {
		return "", fmt.Errorf("%s: not a gitdir file", p)
	}
	d = strings.TrimSpace(d)
	if !filepath.IsAbs(d) {
		d = filepath.Join(root, d)
	}
	return d, nil
}

// operationInProgress names a merge, rebase, cherry-pick or revert in
// progress in the main tree ("" when none).
func operationInProgress(root string) string {
	d, err := gitDir(root)
	if err != nil {
		return "not a git repo"
	}
	for name, what := range map[string]string{
		"MERGE_HEAD": "merge", "rebase-merge": "rebase", "rebase-apply": "rebase",
		"CHERRY_PICK_HEAD": "cherry-pick", "REVERT_HEAD": "revert",
	} {
		if _, err := os.Stat(filepath.Join(d, name)); err == nil {
			return what + " in progress"
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "cannot read git state"
		}
	}
	return ""
}

// worktreeBranch returns the branch checked out in a worktree ("" if none).
func worktreeBranch(ctx context.Context, path string) string {
	out, err := Git(ctx, nil, path, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return out
}
