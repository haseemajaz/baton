package autopilot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"baton/internal/dispatch"
	"baton/internal/satellite"
	"baton/internal/state"
)

// fileChange is one changed file of a run's branch; Binary files have no line counts.
type fileChange struct {
	Path           string
	Added, Deleted int
	Binary         bool
	// Removed: the path no longer exists on the branch (a deletion, or the old name of a rename).
	Removed bool
	// Status is git's letter (A, M, D, T), OldMode and NewMode the file modes ("000000" = absent).
	Status, OldMode, NewMode string
	// Unsafe says why this change can never be auto-merged whatever the globs say ("" = nothing
	// wrong): a symlink, a submodule, a change of type or mode, or a path with control characters.
	Unsafe string
}

// Modes git reports for symlinks and gitlinks (submodules).
const (
	modeSymlink = "120000"
	modeGitlink = "160000"
	modeNone    = "000000"
)

// baseRef is the qualified base branch: a bare name could be a tag or another ref.
func baseRef(r dispatch.Run) string { return "refs/heads/" + r.BaseBranch }

// baseRange is the one place that says what a run changed: the run's own base branch (what Merge
// merges into) up to tip, the branch tip that was reviewed (a sha, so a branch that moves later is
// not what was judged). A per-project base branch changes only what the run records.
func baseRange(r dispatch.Run, tip string) string { return baseRef(r) + "..." + tip }

// errAmbiguousBase: the base branch and the run's branch have more than one merge base (a criss-cross
// history), so what the merge would bring in is not what the three-dot diff shows.
var errAmbiguousBase = errors.New("the branch history has more than one merge base")

// branchTip returns the sha the run's branch points at, "" with an error when it is gone.
func branchTip(ctx context.Context, repo string, r dispatch.Run) (string, error) {
	env, err := dispatch.PushGuardEnv(ctx, os.Environ(), repo)
	if err != nil {
		return "", err
	}
	tip, err := dispatch.Git(ctx, env, repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+r.Branch+"^{commit}")
	if err != nil || strings.TrimSpace(tip) == "" {
		return "", fmt.Errorf("the run's branch %s is gone", r.Branch)
	}
	return strings.TrimSpace(tip), nil
}

// checkBase refuses a history with more than one merge base.
func checkBase(ctx context.Context, repo string, r dispatch.Run, tip string) error {
	env, err := dispatch.PushGuardEnv(ctx, os.Environ(), repo)
	if err != nil {
		return err
	}
	out, err := dispatch.Git(ctx, env, repo, "merge-base", "--all", baseRef(r), tip)
	if err != nil {
		return fmt.Errorf("no common history with %s", r.BaseBranch)
	}
	if n := len(strings.Fields(out)); n != 1 {
		return fmt.Errorf("%w (%d)", errAmbiguousBase, n)
	}
	return nil
}

// ProjectBase is the one place that names a project's base branch: the branch Baton works on for a
// server-homed project (project_home.base_branch, T-49: what a run starts from, Merge merges into and
// BaseGuard keeps the clone on), else the branch checked out in its directory ("" when it cannot be read,
// which counts as a production line).
func ProjectBase(ctx context.Context, db *state.DB, projectID, repo string) string {
	if h, err := satellite.GetHome(db, projectID); err == nil && h.Home == satellite.HomeServer && h.BaseBranch != "" {
		return h.BaseBranch
	}
	env, err := dispatch.PushGuardEnv(ctx, os.Environ(), repo)
	if err != nil {
		return ""
	}
	out, err := dispatch.Git(ctx, env, repo, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// NeedsEye says what in the run's change up to tip the autopilot would never merge on its own under
// cfg's rules (a protected path, a symlink, a submodule or mode change, a deleted test, the size
// limits, a history with more than one merge base); "" when nothing. It reads the diff itself, so a
// review queue can trust it more than any text stored with an approval. An error means the diff could
// not be read: the caller fails closed.
func NeedsEye(ctx context.Context, repo string, r dispatch.Run, tip string, cfg Project) (string, error) {
	if tip == "" {
		return "", errors.New("no commit to check")
	}
	if err := checkBase(ctx, repo, r, tip); err != nil {
		if errors.Is(err, errAmbiguousBase) {
			return err.Error(), nil
		}
		return "", err
	}
	files, err := changedFiles(ctx, repo, r, tip)
	if err != nil {
		return "", err
	}
	globs, lines, maxFiles, _ := cfg.Effective()
	if outcome, why := judge(files, globs, lines, maxFiles); outcome != "" {
		return why, nil
	}
	return "", nil
}

// changedFiles lists the files the run's branch changed against its base branch, up to tip. Renames
// are listed as a delete and an add, so both the old and the new path meet the deny globs. Git is
// asked for NUL-separated output (-z): without it git quotes a path with non-ASCII characters and
// the quoted form would meet no glob.
func changedFiles(ctx context.Context, repo string, r dispatch.Run, tip string) ([]fileChange, error) {
	env, err := dispatch.PushGuardEnv(ctx, os.Environ(), repo)
	if err != nil {
		return nil, err
	}
	rng := baseRange(r, tip)
	raw, err := dispatch.GitRaw(ctx, env, repo, "diff", "--no-renames", "--raw", "-z", "--abbrev=40", rng)
	if err != nil {
		return nil, err
	}
	num, err := dispatch.GitRaw(ctx, env, repo, "diff", "--no-renames", "--numstat", "-z", rng)
	if err != nil {
		return nil, err
	}
	return parseChanges(raw, num), nil
}

// stagedFiles lists what the merge in progress in root brings in (the index against HEAD).
func stagedFiles(ctx context.Context, root string) ([]fileChange, error) {
	env, err := dispatch.PushGuardEnv(ctx, os.Environ(), root)
	if err != nil {
		return nil, err
	}
	raw, err := dispatch.GitRaw(ctx, env, root, "diff", "--cached", "--no-renames", "--raw", "-z", "--abbrev=40", "HEAD")
	if err != nil {
		return nil, err
	}
	num, err := dispatch.GitRaw(ctx, env, root, "diff", "--cached", "--no-renames", "--numstat", "-z", "HEAD")
	if err != nil {
		return nil, err
	}
	return parseChanges(raw, num), nil
}

// parseChanges reads git's `--raw -z` and `--numstat -z` output (NUL-separated, paths verbatim).
func parseChanges(raw, num string) []fileChange {
	byPath := map[string]*fileChange{}
	var order []string
	toks := strings.Split(raw, "\x00")
	for i := 0; i+1 < len(toks); i++ {
		meta := toks[i]
		if !strings.HasPrefix(meta, ":") {
			continue
		}
		f := strings.Fields(meta[1:]) // old mode, new mode, old sha, new sha, status
		path := toks[i+1]
		i++
		if len(f) < 5 {
			continue
		}
		st := f[4][:1]
		c := &fileChange{Path: path, OldMode: f[0], NewMode: f[1], Status: st, Removed: st == "D"}
		c.Unsafe = unsafeChange(c)
		if _, dup := byPath[path]; !dup {
			order = append(order, path)
		}
		byPath[path] = c
	}
	for _, tok := range strings.Split(num, "\x00") {
		parts := strings.SplitN(tok, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		c := byPath[parts[2]]
		if c == nil {
			continue
		}
		if parts[0] == "-" || parts[1] == "-" {
			c.Binary = true
		} else {
			c.Added, _ = strconv.Atoi(parts[0])
			c.Deleted, _ = strconv.Atoi(parts[1])
		}
	}
	out := make([]fileChange, 0, len(order))
	for _, p := range order {
		out = append(out, *byPath[p])
	}
	return out
}

// unsafeChange says why a change can never be auto-merged: a symlink or submodule (they point
// outside what the globs see), a type or mode change (a script made executable), or a path with a
// control character (a path that renders as another).
func unsafeChange(c *fileChange) string {
	for _, r := range c.Path {
		if r < 0x20 || r == 0x7f {
			return "a path with a control character"
		}
	}
	switch {
	case c.OldMode == modeSymlink || c.NewMode == modeSymlink:
		return "a symbolic link"
	case c.OldMode == modeGitlink || c.NewMode == modeGitlink:
		return "a submodule"
	case c.Status == "T":
		return "a change of file type"
	case c.OldMode != modeNone && c.NewMode != modeNone && c.OldMode != c.NewMode:
		return "a change of file mode"
	}
	return ""
}

// removedTests lists the test files the change deletes or renames away.
func removedTests(files []fileChange) []string {
	var out []string
	for _, f := range files {
		if f.Removed && IsTestFile(f.Path) {
			out = append(out, f.Path)
		}
	}
	return out
}

// tooBig says why the change exceeds the limits ("" = it does not).
func tooBig(files []fileChange, maxLines, maxFiles int) string {
	lines := 0
	for _, f := range files {
		if f.Binary {
			return "a binary file changed (" + f.Path + ")"
		}
		lines += f.Added + f.Deleted
	}
	switch {
	case len(files) > maxFiles:
		return fmt.Sprintf("%d files changed (the limit is %d)", len(files), maxFiles)
	case lines > maxLines:
		return fmt.Sprintf("%d lines changed (the limit is %d)", lines, maxLines)
	}
	return ""
}

// diffText returns the unified diff of the run up to tip; cut is true when it did not fit the prompt.
func diffText(ctx context.Context, repo string, r dispatch.Run, tip string) (diff string, cut bool, err error) {
	env, err := dispatch.PushGuardEnv(ctx, os.Environ(), repo)
	if err != nil {
		return "", false, err
	}
	diff, err = dispatch.Git(ctx, env, repo, "diff", "--no-renames", "--no-color", baseRange(r, tip))
	if err != nil {
		return "", false, err
	}
	return diff, len(diff) > maxPromptDiff, nil
}

// judge applies every rule the code enforces on a change set: the unsafe kinds of change, the deny
// globs, deleted or renamed tests and the size limits. outcome is "" when the change may be merged.
func judge(files []fileChange, globs []string, maxLines, maxFiles int) (outcome, detail string) {
	if len(files) == 0 {
		return OutcomeNotApproved, "the run changed nothing"
	}
	for _, f := range files {
		if f.Unsafe != "" {
			return OutcomeDenied, "contains " + f.Unsafe + ": " + listPaths([]string{printable(f.Path)})
		}
	}
	var paths []string
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	if denied := DeniedPaths(globs, paths); len(denied) > 0 {
		return OutcomeDenied, "touches " + listPaths(denied)
	}
	if gone := removedTests(files); len(gone) > 0 {
		return OutcomeDenied, "deletes or renames a test file: " + listPaths(gone)
	}
	if why := tooBig(files, maxLines, maxFiles); why != "" {
		return OutcomeTooBig, why
	}
	return "", ""
}

// printable shows a path with its control characters as ?.
func printable(p string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, p)
}

// sameChange reports whether two change sets are the same files with the same status and modes.
func sameChange(a, b []fileChange) bool {
	if len(a) != len(b) {
		return false
	}
	key := func(f fileChange) string { return f.Status + " " + f.OldMode + " " + f.NewMode + " " + f.Path }
	m := map[string]int{}
	for _, f := range a {
		m[key(f)]++
	}
	for _, f := range b {
		m[key(f)]--
	}
	for _, n := range m {
		if n != 0 {
			return false
		}
	}
	return true
}
