package dispatch

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"baton/internal/gitenv"
)

// maxBundleSize bounds a bundle Baton imports (one run's commits).
const maxBundleSize = 512 << 20

// Git from 2.46 checks the objects of a bundle it fetches when
// fetch.fsckObjects is set; older git needs the explicit check.
const fsckGitMajor, fsckGitMinor = 2, 46

// importOpts are ImportBundle's limits; tests lower them.
type importOpts struct {
	maxSize int64
	// explicitFsck reports whether git needs the explicit object check
	// (nil = ask git for its version).
	explicitFsck func(ctx context.Context) bool
}

// ImportBundle brings a run branch from the runner's bundle into repo and
// returns the branch's new head. The bundle is produced by user baton-agent,
// so it is untrusted: it is opened without following a link and without
// blocking, must be a regular file of at most maxBundleSize, and is copied
// to a file only Baton can write before git reads it (the agent cannot swap
// it meanwhile). The copy must be a bundle `git bundle verify` accepts,
// carry exactly one ref, refs/heads/<branch>, and that branch must descend
// from startSHA. Its objects are checked (fsck) and fetched into a
// temporary ref first; the branch is then created, or fast-forwarded from
// startSHA, with a compare-and-swap. Git runs only in repo (Baton's own);
// the bundle is read as a file, never as a repository.
func ImportBundle(ctx context.Context, env []string, repo, bundle, branch, startSHA, runID string) (string, error) {
	return importBundle(ctx, env, repo, bundle, branch, startSHA, runID, importOpts{maxSize: maxBundleSize})
}

func importBundle(ctx context.Context, env []string, repo, bundle, branch, startSHA, runID string, o importOpts) (string, error) {
	fail := func(format string, a ...any) (string, error) {
		return "", fmt.Errorf("bundle import: "+format, a...)
	}
	want := "refs/heads/" + branch
	if _, err := Git(ctx, env, repo, "check-ref-format", want); err != nil || !strings.HasPrefix(branch, "baton/") {
		return fail("bad branch name %q", branch)
	}
	tmp := "refs/baton-import/" + runID
	if _, err := Git(ctx, env, repo, "check-ref-format", tmp); err != nil {
		return fail("bad run id %q", runID)
	}
	cp, err := privateCopy(bundle, o.maxSize)
	if err != nil {
		return fail("%w", err)
	}
	defer func() { _ = os.Remove(cp) }()
	if _, err := Git(ctx, env, repo, "bundle", "verify", "-q", cp); err != nil {
		return fail("not a valid bundle for this repo: %w", err)
	}
	heads, err := Git(ctx, env, repo, "bundle", "list-heads", cp)
	if err != nil {
		return fail("%w", err)
	}
	lines := strings.Split(heads, "\n")
	sha, ref, _ := strings.Cut(lines[0], " ")
	if len(lines) != 1 || ref != want || !isHex(sha) {
		return fail("the bundle must carry only %s, it has: %s", want, strings.Join(strings.Fields(heads), " "))
	}
	explicit := o.explicitFsck
	if explicit == nil {
		explicit = func(ctx context.Context) bool { return !GitChecksBundles(ctx) }
	}
	if explicit(ctx) {
		if err := fsckBundle(ctx, env, repo, cp); err != nil {
			return fail("%w", err)
		}
	}
	defer func() { _, _ = Git(context.WithoutCancel(ctx), env, repo, "update-ref", "-d", tmp) }()
	if _, err := Git(ctx, env, repo, "-c", "fetch.fsckObjects=true", "-c", "transfer.fsckObjects=true",
		"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", cp, "+"+want+":"+tmp); err != nil {
		return fail("%w", err)
	}
	got, err := Git(ctx, env, repo, "rev-parse", "--verify", tmp+"^{commit}")
	if err != nil || got != sha {
		return fail("fetched %s, the bundle lists %s", got, sha)
	}
	if _, err := Git(ctx, env, repo, "merge-base", "--is-ancestor", startSHA, got); err != nil {
		return fail("%s is not a descendant of the run's base %s", branch, startSHA)
	}
	old := strings.Repeat("0", len(startSHA)) // must not exist yet
	if cur, err := Git(ctx, env, repo, "rev-parse", "--verify", "--quiet", want); err == nil {
		if cur != startSHA {
			return fail("%s moved in this repo during the run (%s, the run started at %s)", branch, cur, startSHA)
		}
		old = startSHA
	}
	if _, err := Git(ctx, env, repo, "update-ref", "-m", "baton: import run "+runID, want, got, old); err != nil {
		return fail("%w", err)
	}
	return got, nil
}

// privateCopy copies the bundle at path to a new 0600 file in the temp dir
// and returns the copy's path. path is opened with O_NOFOLLOW|O_NONBLOCK (a
// link, FIFO or device planted there neither redirects nor blocks the
// read) and must be a regular file of at most max bytes.
func privateCopy(path string, max int64) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	if fi.Size() > max {
		return "", fmt.Errorf("%s is too large (%d bytes, at most %d)", path, fi.Size(), max)
	}
	out, err := os.CreateTemp("", "baton-import-*.bundle")
	if err != nil {
		return "", err
	}
	n, err := io.Copy(out, io.LimitReader(f, max+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > max {
		err = fmt.Errorf("%s is too large (more than %d bytes)", path, max)
	}
	if err != nil {
		_ = os.Remove(out.Name())
		return "", err
	}
	return out.Name(), nil
}

// fsckBundle checks every object in the bundle (git before 2.46 does not
// when fetching from one): its pack is unpacked with --strict into a
// throwaway repository that borrows repo's objects (for thin-pack bases)
// and is removed afterwards, so nothing reaches repo unless it passed.
func fsckBundle(ctx context.Context, env []string, repo, bundle string) error {
	q, err := os.MkdirTemp("", "baton-fsck-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(q) }()
	if _, err := Git(ctx, env, q, "init", "--quiet", "--bare", "."); err != nil {
		return err
	}
	objects, err := Git(ctx, env, repo, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(q, "objects", "info", "alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return err
	}
	f, err := os.Open(bundle)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	br := bufio.NewReader(f)
	for { // the header ends with an empty line; the pack follows
		line, err := br.ReadBytes('\n')
		if err != nil {
			return fmt.Errorf("bundle header: %w", err)
		}
		if bytes.Equal(line, []byte("\n")) {
			break
		}
	}
	cmd := exec.CommandContext(ctx, "git", "-C", q, "unpack-objects", "-q", "--strict")
	if env == nil {
		cmd.Env = gitenv.Environ()
	} else {
		cmd.Env = gitenv.Clean(env)
	}
	cmd.Stdin = br
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("object check (git unpack-objects --strict): %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// GitChecksBundles reports whether the installed git checks the objects of
// a bundle it fetches (2.46 or later); otherwise ImportBundle checks them
// itself.
func GitChecksBundles(ctx context.Context) bool {
	out, err := Git(ctx, nil, "/", "version")
	return err == nil && gitVersionAtLeast(out, fsckGitMajor, fsckGitMinor)
}

var gitVersionRE = regexp.MustCompile(`^git version (\d+)\.(\d+)`)

// gitVersionAtLeast reports whether `git version` output names major.minor
// or later.
func gitVersionAtLeast(out string, major, minor int) bool {
	m := gitVersionRE.FindStringSubmatch(strings.TrimSpace(out))
	if m == nil {
		return false
	}
	ma, _ := strconv.Atoi(m[1])
	mi, _ := strconv.Atoi(m[2])
	return ma > major || (ma == major && mi >= minor)
}

func isHex(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
