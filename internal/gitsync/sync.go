package gitsync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/gitenv"
	"baton/internal/gitident"
	"baton/internal/projects"
	"baton/internal/state"
)

// Remote is the only remote Baton pushes to.
const Remote = "forgejo"

// GitTimeout bounds one local git command (and a clone).
const GitTimeout = 5 * time.Minute

// NetTimeout bounds one fetch or push: a hanging Forgejo must not stall
// the sync loop for long.
const NetTimeout = 2 * time.Minute

// SSHCommand is the ssh every git network call uses: no prompts, the host
// key must already be known, and a dead connection is dropped within a
// minute.
const SSHCommand = "ssh -o BatchMode=yes -o StrictHostKeyChecking=yes -o ConnectTimeout=10 -o ServerAliveInterval=15 -o ServerAliveCountMax=4"

// waitDelay is how long a cancelled git gets after SIGTERM before SIGKILL.
const waitDelay = 10 * time.Second

// Errors.
var (
	// ErrMoved means a push of the main branch was rejected because the
	// remote branch moved; the remote was fetched. Merge again.
	ErrMoved = errors.New("gitsync: the branch moved on Forgejo; fetched, integrate and push again")
	// ErrPaused means the sync needs the owner: a conflict outside BACKLOG.md,
	// unexpected local commits or uncommitted changes. Nothing was lost.
	ErrPaused = errors.New("gitsync: project sync paused")
	// ErrBaseGone means the project's base branch is not on Forgejo (deleted
	// or renamed there). Baton never recreates a branch upstream: the project's
	// sync is paused until the branch is back.
	ErrBaseGone = errors.New("gitsync: the base branch is gone from Forgejo")
)

// bookkeeping files the server commits on its own ("backlog: ..." commits).
var bookkeeping = []string{"BACKLOG.md", "docs/backlog-archive.md"}

// State is the sync state of a project, stored in project_home.
type State struct {
	Ahead, Behind int
	Paused        bool
	Reason        string
	At            time.Time
}

// Syncer runs git for server-homed projects. Git runs git in dir and returns
// trimmed stdout (nil = git with the hook variables stripped, no terminal
// prompts and GitTimeout).
type Syncer struct {
	DB  *state.DB
	Cfg config.Config
	Now func() time.Time
	// Alert, when set, tells the owner about a project whose sync stopped because
	// its base branch vanished from Forgejo (once, when the pause begins).
	Alert func(title, body string)
	Git   func(ctx context.Context, dir string, args ...string) (string, error)
	// Pulls (server role) opens a pull request per run branch in review; nil = off.
	Pulls *Pulls
}

func (s *Syncer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Syncer) git(ctx context.Context, dir string, args ...string) (string, error) {
	if s.Git != nil {
		return s.Git(ctx, dir, args...)
	}
	return RunGit(ctx, dir, args...)
}

// RunGit is the default Syncer.Git. Network commands (fetch, push, clone,
// ls-remote) stop with ctx (SIGTERM first). Every other command is local
// and may mutate the repo (rebase, commit, merge): it runs to its end even
// when ctx is cancelled, so a serve shutdown never leaves a half-done
// rebase or commit behind; GitTimeout still bounds it.
func RunGit(ctx context.Context, dir string, args ...string) (string, error) {
	switch sub := subcommand(args); sub {
	case "fetch", "push", "ls-remote":
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, NetTimeout)
		defer cancel()
	case "clone":
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, GitTimeout)
		defer cancel()
	default:
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), GitTimeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitEnv()
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = waitDelay
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return strings.TrimSpace(string(out)), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// gitEnv is the environment of every git Baton runs for a server project:
// hook variables stripped, no terminal prompts, SSHCommand.
func gitEnv() []string {
	return append(gitenv.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND="+SSHCommand)
}

// subcommand is the git subcommand in args (after any -c key=value pairs).
func subcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-c":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a
		}
	}
	return ""
}

// RepoDir is where Clone puts a project of the create owner (server.forgejo_owner):
// ReposDir/<name>. The server's project row must point there.
func (s *Syncer) RepoDir(name string) string { return filepath.Join(s.Cfg.Server.ReposDir, name) }

// RepoDirFor is where the clone of owner/name goes. Repos of the create owner
// keep ReposDir/<name> (existing clones need no migration). An adopted repo
// goes to ReposDir/<owner>@<name>: one path component (the runner accepts
// repos directly below repos_dir only) and never equal to a create-owner dir,
// because a plain repo name cannot contain "@".
func (s *Syncer) RepoDirFor(owner, name string) string {
	if strings.EqualFold(owner, s.Cfg.Server.ForgejoOwner) {
		return s.RepoDir(name)
	}
	return filepath.Join(s.Cfg.Server.ReposDir, owner+"@"+name)
}

// Clone clones cloneURL into p.Path (RepoDir(p.Name) when the project has no
// path) with the remote named forgejo. An existing clone whose forgejo remote
// has the same URL is kept.
func (s *Syncer) Clone(ctx context.Context, p projects.Project, cloneURL string) error {
	return s.CloneBase(ctx, p, cloneURL, DefaultBase)
}

// CloneBase is Clone for a repo whose base branch is base (an adopted repo's
// default branch): the clone starts on it, never on whatever branch Forgejo's
// HEAD happens to name, and fails when Forgejo has no such branch.
func (s *Syncer) CloneBase(ctx context.Context, p projects.Project, cloneURL, base string) error {
	if err := ValidBaseBranch(base); err != nil {
		return err
	}
	dir := p.Path
	if dir == "" {
		dir = s.RepoDir(p.Name)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		got, err := s.git(ctx, dir, "remote", "get-url", Remote)
		if err != nil || got != cloneURL {
			return fmt.Errorf("gitsync: %s exists and its %s remote is %q, not %q", dir, Remote, got, cloneURL)
		}
		return s.onBase(ctx, dir, base)
	}
	return s.cloneAtomically(ctx, p.Name, cloneURL, dir, base)
}

// cloneAtomically clones into a temporary sibling of dir, checks the result
// (HEAD resolves and is on base) and renames it into place, so dir never holds
// a half-written clone (git creates .git before the clone is complete, and a
// crash mid-clone must not leave a broken directory at the project path). The
// temporary directory is removed on any failure; it is refused when dir
// appeared in the meantime.
func (s *Syncer) cloneAtomically(ctx context.Context, name, cloneURL, dir, base string) error {
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("gitsync: clone %s: %w", name, err)
	}
	tmp, err := mkCloneDir(parent, filepath.Base(dir))
	if err != nil {
		return fmt.Errorf("gitsync: clone %s: %w", name, err)
	}
	done := false
	defer func() {
		if !done {
			_ = os.RemoveAll(tmp)
		}
	}()
	if _, err := s.git(ctx, parent, "clone", "--quiet", "--origin", Remote, "--branch", base, "--", cloneURL, tmp); err != nil {
		return fmt.Errorf("gitsync: clone %s: %w", name, err)
	}
	if _, err := s.git(ctx, tmp, "rev-parse", "--verify", "--quiet", "HEAD"); err != nil {
		return fmt.Errorf("gitsync: clone %s: the clone has no HEAD commit: %w", name, err)
	}
	if err := s.checkBase(ctx, tmp, dir, base); err != nil {
		return err
	}
	if fi, err := os.Lstat(dir); err == nil {
		// Something is at the final path now. An empty directory (which a plain git clone
		// would also fill) is replaced; anything else is refused, never overwritten.
		if !fi.IsDir() {
			return fmt.Errorf("gitsync: clone %s: %s appeared while cloning and is not a directory; not replacing it", name, dir)
		}
		if err := os.Remove(dir); err != nil { // fails unless empty
			return fmt.Errorf("gitsync: clone %s: %s appeared while cloning; not replacing it: %w", name, dir, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("gitsync: clone %s: %w", name, err)
	}
	if err := os.Rename(tmp, dir); err != nil {
		return fmt.Errorf("gitsync: clone %s: %w", name, err)
	}
	done = true
	return nil
}

// mkCloneDir creates the temporary clone directory beside base in parent with
// mode 0777 before the umask, exactly as git clone would create the project
// directory itself: the clone keeps that mode when it is renamed into place
// (os.MkdirTemp would make it 0700, locking out the agent user).
func mkCloneDir(parent, base string) (string, error) {
	for range 10 {
		tmp := filepath.Join(parent, base+".cloning-"+strconv.FormatUint(rand.Uint64(), 36))
		err := os.Mkdir(tmp, 0o777)
		if !errors.Is(err, os.ErrExist) {
			return tmp, err
		}
	}
	return "", fmt.Errorf("no free temporary clone directory beside %s", filepath.Join(parent, base))
}

// onBase checks that dir's HEAD is the branch base: nothing is committed to a
// clone that is anywhere else.
func (s *Syncer) onBase(ctx context.Context, dir, base string) error {
	return s.checkBase(ctx, dir, dir, base)
}

// checkBase is onBase for the repo at dir that will be known as shown.
func (s *Syncer) checkBase(ctx context.Context, dir, shown, base string) error {
	head, err := s.git(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || head != base {
		return fmt.Errorf("gitsync: %s is on %q, not on its base branch %q; check %s out first", shown, head, base, base)
	}
	return nil
}

// Sync brings the project's main branch in step with Forgejo:
//  1. fetch;
//  2. fast-forward main when it has no local commits;
//  3. otherwise rebase local bookkeeping-only commits onto forgejo/main,
//     merging BACKLOG.md conflicts per item (MergeBacklog); any other
//     conflict aborts the rebase and pauses the project;
//  4. push main when it is ahead.
//
// Uncommitted bookkeeping changes are committed first when main is behind.
// It holds the BACKLOG.md lock only while it touches the working tree
// (steps 2-3): fetch and push run without it, so a slow or hanging Forgejo
// never blocks a backlog write. A rebase or merge left behind by a killed
// process is aborted first (event sync_recovered). The state is stored in
// project_home; a paused project returns ErrPaused.
func (s *Syncer) Sync(ctx context.Context, p projects.Project) (State, error) {
	prev, _ := LoadState(s.DB, p.ID)
	st, err := s.syncOnce(ctx, p)
	if errors.Is(err, ErrMoved) { // pushed against a moving main: try once more
		st, err = s.syncOnce(ctx, p)
	}
	st.At = s.now()
	switch {
	case st.Paused && !prev.Paused:
		_ = events.Record(s.DB, "sync_paused", p.ID, fmt.Sprintf("%s: git sync paused: %s", p.Name, cut(st.Reason, 300)))
		if errors.Is(err, ErrBaseGone) && s.Alert != nil {
			s.alertPaused(p, st.Reason)
		}
	case st.Paused && prev.Paused && prev.Reason != st.Reason && errors.Is(err, ErrBaseGone):
		// Already paused for another reason (a conflict, say) and now the base branch is gone too: that is
		// news worth its own event and alert.
		_ = events.Record(s.DB, "sync_paused", p.ID, fmt.Sprintf("%s: git sync paused: %s", p.Name, cut(st.Reason, 300)))
		if s.Alert != nil {
			s.alertPaused(p, st.Reason)
		}
	case !st.Paused && prev.Paused && err == nil:
		_ = events.Record(s.DB, "sync_resumed", p.ID, p.Name+": git sync resumed")
	}
	if serr := s.save(p.ID, st); serr != nil && err == nil {
		err = serr
	}
	return st, err
}

// alertPaused tells the owner that a project's sync stopped. The message leaves Baton (Telegram and the
// other channels), so a work project is not named and its reason, which holds paths and branches, stays here.
func (s *Syncer) alertPaused(p projects.Project, reason string) {
	pol := s.Cfg.Policy()
	if pol.Hidden(p.Profile, p.Name) || pol.Mentions(reason) {
		s.Alert("Baton: a project's sync is paused", "Open Baton to see which one and why.")
		return
	}
	s.Alert("Baton: "+p.Name+" sync paused", cut(reason, 400))
}

func (s *Syncer) syncOnce(ctx context.Context, p projects.Project) (State, error) {
	fail := func(err error) (State, error) { return State{Reason: err.Error()}, err }
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	// --prune: a branch deleted on Forgejo must look missing (PushMissingBranches).
	if _, err := s.git(ctx, p.Path, "fetch", "--quiet", "--prune", Remote); err != nil {
		return fail(fmt.Errorf("gitsync: fetch %s: %w", p.Name, err))
	}
	st, branch, err := s.syncHeld(ctx, p)
	if err != nil || branch == "" {
		return st, err
	}
	if err := s.push(ctx, p.Path, branch); err != nil {
		st.Reason = err.Error()
		return st, err
	}
	st.Ahead = 0
	return st, nil
}

// syncHeld takes the BACKLOG.md lock and runs syncLocked under it; the lock is released by
// defer, so a panic in the sync cannot keep it (the process would hold the flock until exit).
func (s *Syncer) syncHeld(ctx context.Context, p projects.Project) (State, string, error) {
	_, release, err := backlog.OpenStore(p.Path).Hold()
	if err != nil {
		return State{Reason: err.Error()}, "", err
	}
	defer release()
	return s.syncLocked(ctx, p)
}

// syncLocked runs under the BACKLOG.md lock, after the fetch. It returns
// the branch to push ("" = nothing to push).
func (s *Syncer) syncLocked(ctx context.Context, p projects.Project) (State, string, error) {
	dir := p.Path
	fail := func(err error) (State, string, error) { return State{Reason: err.Error()}, "", err }
	if reason, err := s.recover(ctx, p); err != nil {
		return fail(err)
	} else if reason != "" {
		st, err := s.paused(0, 0, reason)
		return st, "", err
	}
	branch, err := s.mainBranch(ctx, p)
	if err != nil {
		return fail(err)
	}
	remote := "refs/remotes/" + Remote + "/" + branch
	if _, err := s.git(ctx, dir, "rev-parse", "--verify", "--quiet", remote); err != nil {
		// The base branch is not on Forgejo. Only a repo Baton created that has no
		// branch at all yet (main, never pushed) is published; a base that vanished
		// from a repo with other branches is never recreated upstream.
		heads, herr := s.remoteHeads(ctx, dir)
		if herr != nil {
			return fail(herr)
		}
		if len(heads) == 0 && s.mayPublish(p, branch) {
			return State{}, branch, nil
		}
		st, err := s.baseGone(p, branch)
		return st, "", err
	}
	ahead, behind, err := s.counts(ctx, dir, remote)
	if err != nil {
		return fail(err)
	}
	if behind > 0 {
		dirty, other, err := s.dirty(ctx, dir)
		if err != nil {
			return fail(err)
		}
		if len(other) > 0 {
			st, err := s.paused(ahead, behind, "uncommitted changes in the server's main tree: "+strings.Join(other, ", "))
			return st, "", err
		}
		if len(dirty) > 0 {
			if err := s.commitBookkeeping(ctx, dir, dirty, "backlog: sync"); err != nil {
				return fail(err)
			}
			ahead++
		}
		if ahead == 0 {
			if _, err := s.git(ctx, dir, "merge", "--quiet", "--ff-only", remote); err != nil {
				return fail(fmt.Errorf("gitsync: fast-forward %s: %w", p.Name, err))
			}
		} else {
			if reason, err := s.onlyBookkeeping(ctx, dir, remote); err != nil {
				return fail(err)
			} else if reason != "" {
				st, err := s.paused(ahead, behind, reason)
				return st, "", err
			}
			if reason, err := s.rebase(ctx, p, remote); err != nil {
				return fail(err)
			} else if reason != "" {
				st, err := s.paused(ahead, behind, reason)
				return st, "", err
			}
		}
		if ahead, behind, err = s.counts(ctx, dir, remote); err != nil {
			return fail(err)
		}
	}
	st := State{Ahead: ahead, Behind: behind}
	if ahead > 0 {
		return st, branch, nil
	}
	return st, "", nil
}

// OpMarker is the file Baton keeps in a repo's git dir while it runs a
// rebase (sync) or merge (review) in the main tree, so that one left behind
// by a killed process can be told from one the owner runs by hand.
const OpMarker = "baton-operation"

// MarkOperation writes OpMarker into dir's git dir; done removes it.
func MarkOperation(ctx context.Context, dir, what string) (done func(), err error) {
	p, err := RunGit(ctx, dir, "rev-parse", "--git-path", OpMarker)
	if err != nil {
		return func() {}, fmt.Errorf("gitsync: mark %s: %w", what, err)
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	body := fmt.Sprintf("%s pid %d at %s\n", what, os.Getpid(), time.Now().UTC().Format(time.RFC3339))
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		return func() {}, fmt.Errorf("gitsync: mark %s: %w", what, err)
	}
	return func() { _ = os.Remove(p) }, nil
}

// recover undoes what a killed Baton left in the main tree: a rebase or
// merge in progress that carries Baton's OpMarker is aborted (the branch
// returns to where it was; event sync_recovered), and leftover BACKLOG.md
// and archive temp files are removed. A rebase or merge without the marker
// is the owner's: it is left alone and returned as a pause reason. It runs
// under the BACKLOG.md lock, so no Baton writer of this repo is active and
// every temp file is stale.
func (s *Syncer) recover(ctx context.Context, p projects.Project) (string, error) {
	removeStaleTemps(p.Path)
	what := ""
	switch {
	case s.rebasing(ctx, p.Path):
		what = "rebase"
	case s.gitPathExists(ctx, p.Path, "MERGE_HEAD"):
		what = "merge"
	case s.gitPathExists(ctx, p.Path, "REVERT_HEAD"):
		what = "revert" // an autopilot or the owner's Revert killed halfway (a revert that stopped on a conflict)
	}
	marked := s.gitPathExists(ctx, p.Path, OpMarker)
	clear := func() {
		if mp, err := s.git(ctx, p.Path, "rev-parse", "--git-path", OpMarker); err == nil {
			if !filepath.IsAbs(mp) {
				mp = filepath.Join(p.Path, mp)
			}
			_ = os.Remove(mp)
		}
	}
	switch {
	case what == "":
		if marked {
			clear() // stale: the operation had finished
		}
		return "", nil
	case !marked:
		return fmt.Sprintf("a %s is in progress in the server's main tree (not Baton's); finish or abort it there", what), nil
	}
	if _, err := s.git(ctx, p.Path, what, "--abort"); err != nil {
		return "", fmt.Errorf("gitsync: abort the interrupted %s in %s: %w", what, p.Name, err)
	}
	clear()
	_ = events.Record(s.DB, "sync_recovered", p.ID, fmt.Sprintf("%s: aborted an interrupted %s in the server's main tree", p.Name, what))
	return "", nil
}

// removeStaleTemps deletes the temp files backlog.Store writes next to
// BACKLOG.md and the archive (".<name>.tmp-*"), regular files only.
func removeStaleTemps(root string) {
	for _, pattern := range []string{
		filepath.Join(root, ".BACKLOG.md.tmp-*"),
		filepath.Join(root, "docs", ".backlog-archive.md.tmp-*"),
	} {
		matches, _ := filepath.Glob(pattern)
		for _, m := range matches {
			if fi, err := os.Lstat(m); err == nil && fi.Mode().IsRegular() {
				_ = os.Remove(m)
			}
		}
	}
}

// remoteHeads lists the branches Forgejo has as of the last fetch (--prune), by
// short name.
func (s *Syncer) remoteHeads(ctx context.Context, dir string) ([]string, error) {
	out, err := s.git(ctx, dir, "for-each-ref", "--format=%(refname)", "refs/remotes/"+Remote+"/")
	if err != nil {
		return nil, fmt.Errorf("gitsync: list %s branches: %w", Remote, err)
	}
	var heads []string
	for _, l := range strings.Fields(out) {
		if b := strings.TrimPrefix(l, "refs/remotes/"+Remote+"/"); b != "HEAD" {
			heads = append(heads, b)
		}
	}
	return heads, nil
}

// mayPublish: Baton may push base to a Forgejo repo that has no branch at all
// only when it made the repo itself: owner = server.forgejo_owner and base
// main. An adopted repo is never populated by Baton, whatever it looks like.
func (s *Syncer) mayPublish(p projects.Project, base string) bool {
	if base != DefaultBase {
		return false
	}
	var repo string
	if err := s.DB.QueryRow(`SELECT COALESCE(forgejo_repo, '') FROM project_home WHERE project_id = ?`, p.ID).Scan(&repo); err != nil {
		return false
	}
	owner, _, _ := strings.Cut(repo, "/")
	return owner != "" && strings.EqualFold(owner, s.Cfg.Server.ForgejoOwner)
}

// baseGone pauses the project: its base branch is not on Forgejo. The reason is
// the same on every round (no counts of other branches in it), so the alert fires
// once and a changed reason always means something new.
func (s *Syncer) baseGone(p projects.Project, base string) (State, error) {
	reason := fmt.Sprintf("the base branch %s of %s is not on Forgejo (deleted or renamed there?). Baton never recreates a branch upstream: restore %s in Forgejo, then sync resumes by itself", base, p.Name, base)
	st, _ := s.paused(0, 0, reason)
	return st, fmt.Errorf("%w: %w: %s", ErrBaseGone, ErrPaused, reason)
}

// CheckBaseUpstream is the guard of a push of the base branch: it must exist on
// Forgejo (ls-remote, so it is current), or the repo must be Baton's own and
// empty. It stops a Merge from recreating a branch deleted upstream.
func (s *Syncer) CheckBaseUpstream(ctx context.Context, p projects.Project, base string) error {
	out, err := s.git(ctx, p.Path, "ls-remote", "--heads", Remote)
	if err != nil {
		return fmt.Errorf("gitsync: ask %s for its branches: %w", Remote, err)
	}
	n := 0
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) == 2 {
			n++
			if f[1] == "refs/heads/"+base {
				return nil
			}
		}
	}
	if n == 0 && s.mayPublish(p, base) {
		return nil
	}
	_, err = s.baseGone(p, base)
	return err
}

func (s *Syncer) paused(ahead, behind int, reason string) (State, error) {
	return State{Ahead: ahead, Behind: behind, Paused: true, Reason: reason}, fmt.Errorf("%w: %s", ErrPaused, reason)
}

// mainBranch is the branch checked out in the main tree. It must be the
// project's base branch (project_home.base_branch): a clone left on another
// branch (an old master line, an agent branch) is never synced, pushed or
// committed to.
func (s *Syncer) mainBranch(ctx context.Context, p projects.Project) (string, error) {
	b, err := s.git(ctx, p.Path, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || b == "" || strings.HasPrefix(b, "baton/") {
		return "", fmt.Errorf("gitsync: %s is not on its base branch (%q): %w", p.Path, b, err)
	}
	if base := BaseBranch(s.DB, p.ID); base != "" && b != base {
		return "", fmt.Errorf("gitsync: %s is on %q but the base branch of %s is %q; check %s out again", p.Path, b, p.Name, base, base)
	}
	return b, nil
}

func (s *Syncer) counts(ctx context.Context, dir, remote string) (ahead, behind int, err error) {
	out, err := s.git(ctx, dir, "rev-list", "--left-right", "--count", "HEAD..."+remote)
	if err != nil {
		return 0, 0, fmt.Errorf("gitsync: compare with %s: %w", remote, err)
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("gitsync: compare with %s: unexpected %q", remote, out)
	}
	ahead, err1 := strconv.Atoi(f[0])
	behind, err2 := strconv.Atoi(f[1])
	if err := errors.Join(err1, err2); err != nil {
		return 0, 0, fmt.Errorf("gitsync: compare with %s: %w", remote, err)
	}
	return ahead, behind, nil
}

// dirty splits the main tree's changed and untracked files into bookkeeping
// files and others. (Not `status --porcelain`: Git trims its output, and the
// leading status column is significant.)
func (s *Syncer) dirty(ctx context.Context, dir string) (bk, other []string, err error) {
	changed, err := s.git(ctx, dir, "diff", "--name-only", "--no-renames", "-z", "HEAD", "--")
	if err != nil {
		return nil, nil, fmt.Errorf("gitsync: changed files: %w", err)
	}
	untracked, err := s.git(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, nil, fmt.Errorf("gitsync: untracked files: %w", err)
	}
	seen := map[string]bool{}
	for _, f := range strings.Split(changed+"\x00"+untracked, "\x00") {
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		if slices.Contains(bookkeeping, f) {
			bk = append(bk, f)
		} else {
			other = append(other, f)
		}
	}
	return bk, other, nil
}

// identity is the identity of Baton's own commits in the repo at dir.
func (s *Syncer) identity(ctx context.Context, dir string) (gitident.Identity, error) {
	id, err := gitident.Resolve(ctx, s.Cfg.Git, dir)
	if err != nil {
		return id, fmt.Errorf("gitsync: %w", err)
	}
	return id, nil
}

// commitBookkeeping commits exactly files (bookkeeping only).
func (s *Syncer) commitBookkeeping(ctx context.Context, dir string, files []string, msg string) error {
	id, err := s.identity(ctx, dir)
	if err != nil {
		return err
	}
	if _, err := s.git(ctx, dir, append([]string{"add", "--"}, files...)...); err != nil {
		return fmt.Errorf("gitsync: stage bookkeeping: %w", err)
	}
	if _, err := s.git(ctx, dir, append(append(id.Args(), "commit", "--quiet", "-m", msg, "--"), files...)...); err != nil {
		return fmt.Errorf("gitsync: commit bookkeeping: %w", err)
	}
	return nil
}

// onlyBookkeeping returns a pause reason when a local commit not on remote
// is a merge or touches anything but the bookkeeping files.
func (s *Syncer) onlyBookkeeping(ctx context.Context, dir, remote string) (string, error) {
	out, err := s.git(ctx, dir, "rev-list", "--parents", remote+"..HEAD")
	if err != nil {
		return "", fmt.Errorf("gitsync: local commits: %w", err)
	}
	for l := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		if len(f) > 2 {
			return fmt.Sprintf("local commit %s is a merge not yet on Forgejo, and Forgejo moved; integrate by hand", short(f[0])), nil
		}
		files, err := s.git(ctx, dir, "diff-tree", "--no-commit-id", "--name-only", "-r", f[0])
		if err != nil {
			return "", fmt.Errorf("gitsync: files of %s: %w", short(f[0]), err)
		}
		for name := range strings.SplitSeq(files, "\n") {
			if name != "" && !slices.Contains(bookkeeping, name) {
				return fmt.Sprintf("local commit %s changes %s (not bookkeeping) and Forgejo moved; integrate by hand", short(f[0]), name), nil
			}
		}
	}
	return "", nil
}

// rebase replays local bookkeeping commits onto remote. Conflicts in
// BACKLOG.md are merged per item with the server's (the replayed commit's)
// version winning; the archive is merged as a union of lines. Any other
// conflict aborts the rebase and returns a pause reason.
func (s *Syncer) rebase(ctx context.Context, p projects.Project, remote string) (string, error) {
	dir := p.Path
	// A rebase commits (committer identity); it never guesses one.
	id, err := s.identity(ctx, dir)
	if err != nil {
		return "", err
	}
	idArgs := id.Args()
	done, err := MarkOperation(ctx, dir, "rebase")
	if err != nil {
		return "", err
	}
	defer done()
	_, err = s.git(ctx, dir, append(slices.Clone(idArgs), "-c", "core.editor=true", "rebase", "--quiet", remote)...)
	for step := 0; err != nil; step++ {
		abort := func(reason string) (string, error) {
			if _, aerr := s.git(context.Background(), dir, "rebase", "--abort"); aerr != nil {
				return "", fmt.Errorf("gitsync: %s; rebase --abort failed: %w", reason, aerr)
			}
			return reason, nil
		}
		if step > 1000 {
			return abort("rebase did not finish")
		}
		conflicted, cerr := s.git(ctx, dir, "diff", "--name-only", "--diff-filter=U")
		if cerr != nil {
			return abort("rebase failed: " + cerr.Error())
		}
		if conflicted == "" {
			// A resolved commit can end up empty: skip it.
			if _, qerr := s.git(ctx, dir, "diff", "--cached", "--quiet"); qerr == nil && s.rebasing(ctx, dir) {
				_, err = s.git(ctx, dir, append(slices.Clone(idArgs), "-c", "core.editor=true", "rebase", "--skip")...)
				continue
			}
			return abort("rebase failed: " + err.Error())
		}
		for f := range strings.SplitSeq(conflicted, "\n") {
			if !slices.Contains(bookkeeping, f) {
				return abort("conflict in " + strings.ReplaceAll(conflicted, "\n", ", ") + " while rebasing bookkeeping commits")
			}
		}
		for f := range strings.SplitSeq(conflicted, "\n") {
			ids, dropped, rerr := s.resolve(ctx, dir, f)
			if rerr != nil {
				return abort("cannot merge " + f + ": " + rerr.Error())
			}
			if len(ids) > 0 {
				_ = events.Record(s.DB, "backlog_conflict", p.ID, fmt.Sprintf("%s: BACKLOG.md changed on both sides for %s; see the Conflict notes",
					p.Name, strings.Join(ids, ", ")))
			}
			if dropped {
				_ = events.Record(s.DB, "backlog_conflict", p.ID, fmt.Sprintf("%s: BACKLOG.md text outside the items changed on Forgejo and was not merged; "+
					"the server's text was kept, the other version is in Forgejo's history", p.Name))
			}
		}
		_, err = s.git(ctx, dir, append(slices.Clone(idArgs), "-c", "core.editor=true", "rebase", "--continue")...)
	}
	return "", nil
}

func (s *Syncer) rebasing(ctx context.Context, dir string) bool {
	return s.gitPathExists(ctx, dir, "rebase-merge") || s.gitPathExists(ctx, dir, "rebase-apply")
}

// gitPathExists reports whether name exists in the repo's git dir.
func (s *Syncer) gitPathExists(ctx context.Context, dir, name string) bool {
	p, err := s.git(ctx, dir, "rev-parse", "--git-path", name)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	_, err = os.Stat(p)
	return err == nil
}

// resolve merges one conflicted bookkeeping file during a rebase and stages
// it. In a rebase stage 2 is the upstream (Forgejo) and stage 3 the local
// commit being replayed (the server's). It returns the IDs that got a
// Conflict note and whether upstream text outside the items was dropped.
func (s *Syncer) resolve(ctx context.Context, dir, file string) ([]string, bool, error) {
	base, upstream, local, err := s.stages(ctx, dir, file)
	if err != nil {
		return nil, false, err
	}
	var out []byte
	var ids []string
	dropped := false
	if file == "BACKLOG.md" {
		out, ids, err = MergeBacklog(base, local, upstream)
		if err != nil {
			return nil, false, err
		}
		dropped = droppedText(base, local, upstream)
	} else {
		out = unionLines(upstream, local)
	}
	path := filepath.Join(dir, file)
	if err := os.WriteFile(path, out, 0o644); err != nil {
		return nil, false, fmt.Errorf("write %s: %w", file, err)
	}
	if _, err := s.git(ctx, dir, "add", "--", file); err != nil {
		return nil, false, err
	}
	return ids, dropped, nil
}

// stages reads the three index stages of a conflicted file byte for byte
// (git checkout-index into temp files; a missing stage is nil).
func (s *Syncer) stages(ctx context.Context, dir, file string) (base, ours, theirs []byte, err error) {
	out, err := s.git(ctx, dir, "checkout-index", "--stage=all", "--temp", "--", file)
	if err != nil {
		return nil, nil, nil, err
	}
	names, _, _ := strings.Cut(out, "\t")
	f := strings.Fields(names)
	if len(f) != 3 {
		return nil, nil, nil, fmt.Errorf("checkout-index: unexpected %q", out)
	}
	read := func(name string) ([]byte, error) {
		if name == "." {
			return nil, nil
		}
		p := filepath.Join(dir, name)
		defer func() { _ = os.Remove(p) }()
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("read stage of %s: %w", file, err)
		}
		return b, nil
	}
	var errs [3]error
	base, errs[0] = read(f[0])
	ours, errs[1] = read(f[1])
	theirs, errs[2] = read(f[2])
	return base, ours, theirs, errors.Join(errs[:]...)
}

// unionLines is a followed by the lines of b that a lacks (append-only files).
func unionLines(a, b []byte) []byte {
	have := map[string]bool{}
	for _, l := range splitSrc(a) {
		have[l.text] = true
	}
	out := append([]byte(nil), a...)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	for _, l := range splitSrc(b) {
		if strings.TrimSpace(l.text) != "" && !have[l.text] {
			out = append(out, l.text+"\n"...)
			have[l.text] = true
		}
	}
	return out
}

// push pushes refs/heads/branch to the forgejo remote, fast-forward only.
// When the push fails because the remote branch moved, it fetches and
// returns ErrMoved.
func (s *Syncer) push(ctx context.Context, dir, branch string) error {
	ref := "refs/heads/" + branch
	_, err := s.git(ctx, dir, "push", "--quiet", Remote, ref+":"+ref)
	if err == nil {
		return nil
	}
	if _, ferr := s.git(ctx, dir, "fetch", "--quiet", Remote); ferr != nil {
		return pushFailure(branch, err)
	}
	remote := "refs/remotes/" + Remote + "/" + branch
	if _, verr := s.git(ctx, dir, "rev-parse", "--verify", "--quiet", remote); verr != nil {
		return pushFailure(branch, err)
	}
	if _, aerr := s.git(ctx, dir, "merge-base", "--is-ancestor", remote, ref); aerr != nil {
		return fmt.Errorf("%w: %s: %w", ErrMoved, branch, err)
	}
	return pushFailure(branch, err)
}

// ErrBotCannotPush: Forgejo refused a push of the base branch because the
// branch is protected and the bot is not allowed through. It is the owner's to
// fix in Forgejo (the rule's push list) or by merging by hand; retrying is
// pointless.
var ErrBotCannotPush = errors.New("gitsync: push refused by a protection rule")

// pushFailure wraps a refused push: a protection rule gets its own message
// ("the bot cannot push to <base>") instead of a raw git error.
func pushFailure(branch string, err error) error {
	l := strings.ToLower(err.Error())
	if strings.Contains(l, "protected branch") || strings.Contains(l, "is protected") || strings.Contains(l, "not allowed to push") {
		return fmt.Errorf("%w: the bot cannot push to %s: it is protected in Forgejo and the bot is not on the rule's push list; add the bot there, or merge Baton's commits by hand (%w)", ErrBotCannotPush, branch, err)
	}
	return fmt.Errorf("gitsync: push %s: %w", branch, err)
}

// PushMain pushes the main tree's branch to Forgejo. If Forgejo moved
// meanwhile it fetches and returns ErrMoved; nothing is forced.
func (s *Syncer) PushMain(ctx context.Context, p projects.Project) error {
	branch, err := s.mainBranch(ctx, p)
	if err != nil {
		return err
	}
	if err := s.CheckBaseUpstream(ctx, p, branch); err != nil {
		return err
	}
	return s.push(ctx, p.Path, branch)
}

// PushBranch pushes an agent branch (baton/...) to Forgejo, fast-forward only.
func (s *Syncer) PushBranch(ctx context.Context, p projects.Project, branch string) error {
	if !strings.HasPrefix(branch, "baton/") || strings.ContainsAny(branch, ": +^~") {
		return fmt.Errorf("gitsync: refusing to push %q: only baton/ agent branches", branch)
	}
	ref := "refs/heads/" + branch
	if _, err := s.git(ctx, p.Path, "push", "--quiet", Remote, ref+":"+ref); err != nil {
		return fmt.Errorf("gitsync: push %s: %w", branch, err)
	}
	return nil
}

// PushMissingBranches pushes the agent branches in branches (the In-review
// runs' branches) that exist locally but not on Forgejo, as of the last
// fetch: a push that failed after a run is retried here. Other names are
// ignored.
func (s *Syncer) PushMissingBranches(ctx context.Context, p projects.Project, branches []string) error {
	var errs []error
	for _, b := range branches {
		if !strings.HasPrefix(b, "baton/") {
			continue
		}
		if _, err := s.git(ctx, p.Path, "rev-parse", "--verify", "--quiet", "refs/heads/"+b); err != nil {
			continue // gone locally (merged or discarded meanwhile)
		}
		if _, err := s.git(ctx, p.Path, "rev-parse", "--verify", "--quiet", "refs/remotes/"+Remote+"/"+b); err == nil {
			continue
		}
		errs = append(errs, s.PushBranch(ctx, p, b))
	}
	return errors.Join(errs...)
}

// PushRunBranch is PushBranch for a project ID (the dispatcher's AfterRun).
func (s *Syncer) PushRunBranch(ctx context.Context, projectID, branch string) error {
	p, err := projects.Get(s.DB, projectID)
	if err != nil {
		return err
	}
	return s.PushBranch(ctx, p, branch)
}

// syncDetail is the JSON in project_home.sync_detail.
type syncDetail struct {
	Ahead  int    `json:"ahead"`
	Behind int    `json:"behind"`
	Reason string `json:"reason,omitempty"`
}

// Values of project_home.sync_state.
const (
	SyncOK     = "ok"
	SyncPaused = "paused"
	SyncError  = "error"
)

func (s *Syncer) save(projectID string, st State) error {
	kind := SyncOK
	switch {
	case st.Paused:
		kind = SyncPaused
	case st.Reason != "":
		kind = SyncError
	}
	b, err := json.Marshal(syncDetail{st.Ahead, st.Behind, st.Reason})
	if err != nil {
		return fmt.Errorf("gitsync: state: %w", err)
	}
	_, err = s.DB.Exec(`INSERT INTO project_home (project_id, sync_state, sync_detail, synced_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(project_id) DO UPDATE SET sync_state = excluded.sync_state, sync_detail = excluded.sync_detail, synced_at = excluded.synced_at`,
		projectID, kind, string(b), st.At.Unix())
	if err != nil {
		return fmt.Errorf("gitsync: save state: %w", err)
	}
	return nil
}

// LoadState returns the stored sync state of a project (zero State when it
// never synced).
func LoadState(db *state.DB, projectID string) (State, error) {
	var kind, detail sql.NullString
	var at sql.NullInt64
	err := db.QueryRow(`SELECT sync_state, sync_detail, synced_at FROM project_home WHERE project_id = ?`, projectID).Scan(&kind, &detail, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return State{}, nil
	}
	if err != nil {
		return State{}, fmt.Errorf("gitsync: load state: %w", err)
	}
	var d syncDetail
	if detail.String != "" {
		if err := json.Unmarshal([]byte(detail.String), &d); err != nil {
			return State{}, fmt.Errorf("gitsync: load state: %w", err)
		}
	}
	st := State{Ahead: d.Ahead, Behind: d.Behind, Paused: kind.String == SyncPaused, Reason: d.Reason}
	if at.Valid && at.Int64 > 0 {
		st.At = time.Unix(at.Int64, 0)
	}
	return st, nil
}

// ServerProjects lists the projects whose home is the server (the sync loop's
// work list).
func ServerProjects(db *state.DB) ([]projects.Project, error) {
	rows, err := db.Query(`SELECT project_id FROM project_home WHERE home = 'server' ORDER BY project_id`)
	if err != nil {
		return nil, fmt.Errorf("gitsync: server projects: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("gitsync: server projects: %w", err)
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("gitsync: server projects: %w", err)
	}
	out := make([]projects.Project, 0, len(ids))
	for _, id := range ids {
		p, err := projects.Get(db, id)
		if err != nil {
			return nil, fmt.Errorf("gitsync: server project %s: %w", id, err)
		}
		out = append(out, p)
	}
	return out, nil
}

func short(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
