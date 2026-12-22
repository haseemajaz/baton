package satellite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/gitenv"
	"baton/internal/gitsync"
	"baton/internal/projects"
	"baton/internal/state"
)

// ProjectHome is a project's project_home row (defaults when there is none).
type ProjectHome struct {
	ProjectID   string
	Home        string // HomeLocal or HomeServer
	Upload      bool
	ForgejoRepo string
	// DispatchHold (server role): the dispatcher starts no agent of this
	// project on its own until the owner allows it in the browser.
	DispatchHold bool
	// BaseBranch (server-homed): the branch the server works on, "main" unless
	// the repo was adopted with another default branch (gitsync.BaseBranch).
	BaseBranch string
}

// GetHome returns the project's home; a project without a row is local
// with uploads off and not held.
func GetHome(db *state.DB, projectID string) (ProjectHome, error) {
	h := ProjectHome{ProjectID: projectID, Home: HomeLocal}
	var upload, hold int
	var repo sql.NullString
	err := db.QueryRow(`SELECT home, upload, forgejo_repo, dispatch_hold, base_branch FROM project_home WHERE project_id = ?`, projectID).Scan(&h.Home, &upload, &repo, &hold, &h.BaseBranch)
	if errors.Is(err, sql.ErrNoRows) {
		return h, nil
	}
	if err != nil {
		return h, fmt.Errorf("project home %s: %w", projectID, err)
	}
	h.Upload, h.ForgejoRepo, h.DispatchHold = upload == 1, repo.String, hold == 1
	return h, nil
}

// AgentsHeld reports whether the dispatcher must start no agent of a project on its own (server role):
// anything that is not a project homed on the server and released by the owner is held. A project without a
// server home (a registration that was undone, a leftover row, no row at all) is held, and so is an
// unreadable home: fail closed. The server role's dispatcher and Telegram's autostart both ask this.
func AgentsHeld(db *state.DB, projectID string) bool {
	h, err := GetHome(db, projectID)
	return err != nil || h.Home != HomeServer || h.DispatchHold
}

// SetDispatchHold holds or releases the automatic dispatch of a project's
// agents (server role). Only the owner's browser session may release it.
func SetDispatchHold(db *state.DB, projectID string, hold bool) error {
	v := 0
	if hold {
		v = 1
	}
	if _, err := db.Exec(`INSERT INTO project_home (project_id, dispatch_hold) VALUES (?, ?)
		ON CONFLICT(project_id) DO UPDATE SET dispatch_hold = excluded.dispatch_hold`, projectID, v); err != nil {
		return fmt.Errorf("dispatch hold of %s: %w", projectID, err)
	}
	return nil
}

// ErrHomedOnServer refuses a local write to the backlog of a project whose
// home is the server (satellite role): the server is its single writer.
var ErrHomedOnServer = errors.New("homed on the server")

// RefuseHomed returns an error wrapping ErrHomedOnServer when this machine,
// in role, must not write p's backlog or run its agents: a satellite and a
// server-homed project. An unreadable home refuses too.
func RefuseHomed(db *state.DB, role string, p projects.Project) error {
	if role != config.RoleSatellite {
		return nil
	}
	h, err := GetHome(db, p.ID)
	if err != nil {
		return fmt.Errorf("%s: %w", p.Name, err)
	}
	if h.Home == HomeServer {
		return fmt.Errorf("%s is %w; its backlog is written there (baton MCP tools or the server's UI)", p.Name, ErrHomedOnServer)
	}
	return nil
}

func setHome(x execer, projectID, home, key string) error {
	_, err := x.Exec(`INSERT INTO project_home (project_id, home, forgejo_repo) VALUES (?, ?, ?)
		ON CONFLICT(project_id) DO UPDATE SET home = excluded.home, forgejo_repo = excluded.forgejo_repo`, projectID, home, key)
	if err != nil {
		return fmt.Errorf("set home of %s: %w", projectID, err)
	}
	return nil
}

// SetUpload switches metadata uploads of a work project (profile work, the
// configured work_profile_name) on or off. Off (the default) sends nothing
// but totals under a pseudonym.
func SetUpload(db *state.DB, cfg config.Config, p projects.Project, on bool) error {
	if !cfg.IsWork(p.Profile) {
		return fmt.Errorf("%s is not a work project (profile %s): uploads apply to work projects only", p.Name, p.Profile)
	}
	v := 0
	if on {
		v = 1
	}
	if _, err := db.Exec(`INSERT INTO project_home (project_id, upload) VALUES (?, ?)
		ON CONFLICT(project_id) DO UPDATE SET upload = excluded.upload`, p.ID, v); err != nil {
		return fmt.Errorf("set upload of %s: %w", p.Name, err)
	}
	return nil
}

// errNoWorkProfile guards the callers that must know which projects are
// work projects: without the name every such decision would treat them as
// private, so they refuse instead.
var errNoWorkProfile = errors.New("satellite: work profile name not set")

// HomeAPI is the server side of a home move (Client implements it).
type HomeAPI interface {
	// HomeInfo tells the Mac which remotes are the server's Forgejo and
	// which orgs it adopts repos from.
	HomeInfo(ctx context.Context) (HomeInfo, error)
	// EnsureHome asks for the repo to push to: owner "" creates name in the
	// server's own org; an adopt org's existing repo is looked up instead.
	EnsureHome(ctx context.Context, owner, name, localID string) (HomeMoveResponse, error)
	CloneHome(ctx context.Context, key string) (HomeCloneResponse, error)
}

// MoveOption changes how a move picks its repo.
type MoveOption func(*moveOpts)

type moveOpts struct {
	create bool
	// digest, when set, is the PreviewDigest the owner confirmed: Move compares it
	// with the preview of its own single check and moves nothing on a mismatch.
	digest string
}

// ErrPreviewChanged is returned by Move when the project no longer matches
// the preview it was asked to carry out (ExpectDigest).
var ErrPreviewChanged = errors.New("the project changed since the preview")

// ExpectDigest makes Move carry out only the preview with this digest.
func ExpectDigest(d string) MoveOption { return func(o *moveOpts) { o.digest = d } }

// ForceCreate creates a new repo in the server's own org even when a remote
// of the project names an existing repo in an adopt org (`--create`).
func ForceCreate() MoveOption { return func(o *moveOpts) { o.create = true } }

func newMoveOpts(opts []MoveOption) moveOpts {
	var o moveOpts
	for _, f := range opts {
		f(&o)
	}
	return o
}

// ExecFunc runs a program in dir and returns its combined output.
type ExecFunc func(ctx context.Context, dir, name string, args ...string) ([]byte, error)

// DefaultExec runs the program with repository-local git variables removed.
func DefaultExec(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = gitenv.Environ()
	if name == "git" {
		cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND="+gitsync.SSHCommand)
	}
	return cmd.CombinedOutput()
}

// ErrMoveRefused is returned by Move when the preview has refusals.
var ErrMoveRefused = errors.New("home move refused")

// Mover moves a private project's home from the Mac to the server. It is
// the Mac's only push: main and the owner's branches to the forgejo remote,
// never baton/* branches, never forced.
type Mover struct {
	DB     *state.DB
	Server HomeAPI
	Exec   ExecFunc // nil = DefaultExec

	mu sync.Mutex // one home move at a time (TryLock)
	// moving is the project the move holding mu works on ("" = none).
	movingMu sync.Mutex
	moving   string
	// Cfg decides which projects are work projects (config work_profile_name and its fail-closed rule):
	// they never move.
	Cfg config.Config
}

// Preview is what a move would do, and why it would be refused.
type Preview struct {
	Project projects.Project
	Repo    string // Forgejo repo name the server is asked for (RepoName of the project name, or the adopted repo's name)
	// Adopt: the project's remote Adopt.Remote names an existing repo in an
	// adopt org; the move homes the project on it and creates nothing.
	Adopt *adoptTarget
	// Owner is the org the repo is created in (the server's forgejo_owner),
	// when the server told it; "" when no server answer was needed.
	Owner    string
	Remote   string   // existing forgejo remote URL; "" = added from the server's answer
	Branches []string // pushed
	Skipped  []string // baton/* branches that stay local
	Refusals []string
}

// String renders the preview for the CLI.
func (pv Preview) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "move %s (%s) to the server\n", pv.Project.Name, pv.Project.Path)
	remote := pv.Remote
	if remote == "" {
		remote = "the Forgejo repo the server creates"
		if pv.Adopt != nil {
			remote = "the adopted repo's SSH URL from the server"
		}
	}
	if pv.Adopt != nil {
		fmt.Fprintf(&b, "  adopt existing repo %s/%s (remote %s); nothing is created\n", pv.Adopt.Owner, pv.Adopt.Name, pv.Adopt.Remote)
	} else if pv.Owner != "" {
		fmt.Fprintf(&b, "  create %s/%s\n", pv.Owner, pv.Repo)
	}
	fmt.Fprintf(&b, "  forgejo repo name: %s\n", pv.Repo)
	fmt.Fprintf(&b, "  remote forgejo: %s\n", remote)
	local := pv.Skipped
	if pv.Adopt != nil {
		// An existing repo is never filled with this Mac's other branches: only the branch the server works on goes.
		b.WriteString("  push (never forced): only the repo's default branch, which the server names when the move starts (refused before any push if this project lacks it); no other branch is pushed\n")
		local = append(append([]string{}, pv.Branches...), pv.Skipped...)
		slices.Sort(local)
	} else {
		fmt.Fprintf(&b, "  push (never forced): %s\n", strings.Join(pv.Branches, ", "))
	}
	if len(local) > 0 {
		fmt.Fprintf(&b, "  stay local: %s\n", strings.Join(local, ", "))
	}
	b.WriteString("  then the server clones it and owns its backlog\n")
	for _, r := range pv.Refusals {
		fmt.Fprintf(&b, "  REFUSED: %s\n", r)
	}
	return b.String()
}

func (m *Mover) exec(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	if m.Exec != nil {
		return m.Exec(ctx, dir, name, args...)
	}
	return DefaultExec(ctx, dir, name, args...)
}

func (m *Mover) git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := m.exec(ctx, dir, "git", args...)
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Preview inspects the project and lists the refusals: a work project, a
// project already on the server, an active or In review run, a dirty tree,
// a merge or rebase in progress, no main branch, or gitleaks findings in
// the history.
func (m *Mover) Preview(ctx context.Context, p projects.Project, opts ...MoveOption) (Preview, error) {
	o := newMoveOpts(opts)
	pv := Preview{Project: p, Repo: RepoName(p.Name)}
	refuse := func(f string, a ...any) { pv.Refusals = append(pv.Refusals, fmt.Sprintf(f, a...)) }
	if m.Cfg.IsWork(p.Profile) {
		refuse("work projects (profile %s) stay on this machine", p.Profile)
	}
	h, err := GetHome(m.DB, p.ID)
	if err != nil {
		return pv, err
	}
	if h.Home == HomeServer {
		refuse("already homed on the server (%s)", h.ForgejoRepo)
	}
	if !p.Git {
		refuse("%s", m.notGitRefusal(p))
		return pv, nil
	}
	runs, err := dispatch.ListRuns(m.DB, dispatch.StateRunning, dispatch.StateReview)
	if err != nil {
		return pv, err
	}
	for _, r := range runs {
		if r.ProjectID == p.ID {
			refuse("agent run of %s is %s; merge, send back or discard it first", r.ItemID, r.State)
		}
	}
	if out, err := m.git(ctx, p.Path, "status", "--porcelain"); err != nil {
		refuse("git status failed")
	} else if out != "" {
		refuse("uncommitted changes; commit or stash them first")
	}
	if op, err := m.operation(ctx, p.Path); err != nil {
		refuse("cannot read the git state")
	} else if op != "" {
		refuse("%s in progress; finish or abort it first", op)
	}
	// Full ref names: refname:short turns into "heads/x" when a tag x exists.
	refs, err := m.git(ctx, p.Path, "for-each-ref", "--format=%(refname)", "refs/heads/")
	if err != nil {
		refuse("cannot list branches")
	}
	for _, ref := range strings.Fields(refs) {
		b, ok := strings.CutPrefix(ref, "refs/heads/")
		if !ok {
			continue
		}
		if strings.HasPrefix(b, "baton/") {
			pv.Skipped = append(pv.Skipped, b)
		} else {
			pv.Branches = append(pv.Branches, b)
		}
	}
	listed := err == nil
	if url, err := m.git(ctx, p.Path, "remote", "get-url", "forgejo"); err == nil {
		pv.Remote = url
	}
	if !o.create {
		m.detectAdoption(ctx, &pv, refuse)
	}
	// A new repo is made with main. An adopted repo is worked on at its default branch, which only the
	// server's answer names; Move checks that this project has it before anything is pushed.
	if listed && pv.Adopt == nil && !slices.Contains(pv.Branches, gitsync.DefaultBase) {
		refuse("no main branch; the server syncs main")
	}
	if _, err := m.exec(ctx, p.Path, "gitleaks", "detect", "--source", ".", "--log-opts=--all", "--redact", "--no-banner", "--exit-code", "1"); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			refuse("gitleaks is not installed; the history must be scanned before it leaves the Mac")
		} else {
			refuse("gitleaks found secrets in the history (run `gitleaks detect --log-opts=--all --redact` in %s)", p.Path)
		}
	}
	return pv, nil
}

// Bounds of the look for repositories inside a folder that is not one.
const (
	nestedListLimit = 500 // directory entries read
	nestedNamed     = 3   // repositories named in the refusal
)

// notGitRefusal says why a folder without git cannot move and, when its direct
// children hold git repositories, names them and the way on. Baton never looks
// inside a project for another one, so a nested repository has to leave the
// folder before a scan finds it. Nothing is named for a work project, and no
// folder name that mentions a restricted term (the refusal reaches the server).
func (m *Mover) notGitRefusal(p projects.Project) string {
	const plain = "not a git repository"
	if m.Cfg.IsWork(p.Profile) {
		return plain
	}
	var names []string
	for _, n := range nestedRepos(p.Path) {
		if !m.Cfg.Policy().Mentions(n) {
			names = append(names, fmt.Sprintf("%q", n))
		}
	}
	if len(names) == 0 {
		return plain
	}
	what := "a git repository in its folder " + names[0]
	if len(names) > 1 {
		what = "git repositories in its folders " + strings.Join(names[:min(len(names), nestedNamed)], ", ")
		if len(names) > nestedNamed {
			what += " and more"
		}
	}
	return plain + ", but it holds " + what + ". To track one as its own project, move it out of this folder " +
		"(Baton does not look inside a project) and run `baton scan`; or, if it is already in Forgejo, adopt it " +
		"on the server: Projects, \"Adopt from Forgejo\" (or `baton home adopt <owner/repo>`)"
}

// nestedRepos returns the sorted names of the direct children of dir that hold
// a .git directory or file. Symlinks are never followed, hidden folders and
// node_modules are skipped, and an unreadable folder yields nothing.
func nestedRepos(dir string) []string {
	f, err := os.Open(dir)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	// A partial listing (error or the limit) still names what it saw.
	entries, _ := f.ReadDir(nestedListLimit)
	var out []string
	for _, e := range entries {
		n := e.Name()
		// DirEntry types come from lstat: a symlink to a directory is not a directory here.
		if !e.IsDir() || strings.HasPrefix(n, ".") || n == "node_modules" {
			continue
		}
		fi, err := os.Lstat(filepath.Join(dir, n, ".git"))
		if err == nil && (fi.IsDir() || fi.Mode().IsRegular()) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// detectAdoption sets pv.Adopt (and pv.Repo) when a remote of the project
// names an existing repo in an adopt org of the server. It asks the server
// only when the project has a remote to look at; when the server cannot be
// asked the move is refused rather than risking a duplicate repo.
func (m *Mover) detectAdoption(ctx context.Context, pv *Preview, refuse func(string, ...any)) {
	if m.Server == nil {
		return
	}
	names, err := m.git(ctx, pv.Project.Path, "remote")
	if err != nil || strings.TrimSpace(names) == "" {
		return
	}
	remotes := map[string]string{}
	for _, n := range strings.Fields(names) {
		if u, err := m.git(ctx, pv.Project.Path, "remote", "get-url", n); err == nil {
			remotes[n] = u
		}
	}
	// Only URLs that parse as <host>/<owner>/<name> are worth asking about.
	if !slices.ContainsFunc(slices.Collect(maps.Values(remotes)), func(u string) bool { _, ok := parseRemote(u); return ok }) {
		return
	}
	info, err := m.Server.HomeInfo(ctx)
	if err != nil {
		refuse("cannot ask the server whether the repo exists already: %v (use --create to make a new repo)", err)
		return
	}
	pv.Owner = info.Owner
	t, err := findAdoptTarget(info, remotes)
	if err != nil {
		refuse("%v", err)
		return
	}
	if t != nil {
		pv.Adopt, pv.Repo = t, t.Name
	}
}

// operation returns the git operation in progress ("" = none).
func (m *Mover) operation(ctx context.Context, root string) (string, error) {
	dir, err := m.git(ctx, root, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	for _, f := range []struct{ name, what string }{
		{"MERGE_HEAD", "merge"}, {"rebase-merge", "rebase"}, {"rebase-apply", "rebase"},
		{"CHERRY_PICK_HEAD", "cherry-pick"}, {"REVERT_HEAD", "revert"},
	} {
		if _, err := os.Stat(filepath.Join(dir, f.name)); err == nil {
			return f.what, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	return "", nil
}

// checkCloneURL refuses a clone URL the server sent that is not a plain ssh
// URL on one of the hosts the server names as its Forgejo (the check
// followRekey makes for a re-pointed remote).
func (m *Mover) checkCloneURL(ctx context.Context, u string) error {
	if !safeRemoteURL(u) {
		return fmt.Errorf("server sent an unsafe forgejo URL; nothing was pushed")
	}
	info, err := m.Server.HomeInfo(ctx)
	if err != nil {
		return fmt.Errorf("ask the server for its Forgejo hosts: %w", err)
	}
	host := remoteHost(u)
	if host == "" || !slices.ContainsFunc(info.Hosts, func(x string) bool { return strings.EqualFold(x, host) }) {
		return fmt.Errorf("server sent a forgejo URL on %q, which is not one of its Forgejo hosts; nothing was pushed", host)
	}
	return nil
}

// Move re-checks the preview and, without refusals, has the server ensure
// the Forgejo repo, adds the forgejo remote, pushes main and the non-baton
// branches (atomically; into an adopted repo only its base branch), has the server clone the repo and records home =
// server. The project stays tracked here: its MCP calls go to the server,
// and this Mac neither writes its backlog nor runs its agents any more
// (RefuseHomed, the dispatcher's Skip).
func (m *Mover) Move(ctx context.Context, p projects.Project, opts ...MoveOption) (Preview, HomeCloneResponse, error) {
	o := newMoveOpts(opts)
	pv, err := m.Preview(ctx, p, opts...)
	if err != nil {
		return pv, HomeCloneResponse{}, err
	}
	if o.digest != "" && PreviewDigest(pv) != o.digest {
		return pv, HomeCloneResponse{}, ErrPreviewChanged
	}
	if len(pv.Refusals) > 0 {
		return pv, HomeCloneResponse{}, fmt.Errorf("%w: %s", ErrMoveRefused, strings.Join(pv.Refusals, "; "))
	}
	owner := ""
	if pv.Adopt != nil {
		owner = pv.Adopt.Owner
	}
	ens, err := m.Server.EnsureHome(ctx, owner, pv.Repo, p.ID)
	if err != nil {
		return pv, HomeCloneResponse{}, fmt.Errorf("server: %w", err)
	}
	if pv.Adopt != nil && !strings.EqualFold(ens.Key, owner+"/"+pv.Repo) {
		return pv, HomeCloneResponse{}, fmt.Errorf("server answered %s for the adopted repo %s/%s; nothing was pushed", ens.Key, owner, pv.Repo)
	}
	// The server clones the repo's base branch (its default branch when adopted): this project must have it.
	base := ens.BaseBranch
	if base == "" {
		base = gitsync.DefaultBase
	}
	if !slices.Contains(pv.Branches, base) {
		return pv, HomeCloneResponse{}, fmt.Errorf("the server works on %s for %s, but this project has no local branch %s; nothing was pushed (check it out or fetch it, then run the move again)", base, ens.Key, base)
	}
	switch {
	case pv.Remote == "":
		// The URL comes from the server: only an ssh URL without credentials on one of its Forgejo hosts becomes a remote.
		if err := m.checkCloneURL(ctx, ens.CloneURL); err != nil {
			return pv, HomeCloneResponse{}, err
		}
		if _, err := m.git(ctx, p.Path, "remote", "add", "forgejo", ens.CloneURL); err != nil {
			return pv, HomeCloneResponse{}, err
		}
	case pv.Remote != ens.CloneURL:
		return pv, HomeCloneResponse{}, fmt.Errorf("remote forgejo points to %s but the server's repo is %s; fix the remote and retry", pv.Remote, ens.CloneURL)
	}
	// The branches go together or not at all, and a refused push homes nothing: the move can be run again. An adopted repo gets
	// only its base branch: the repo is not Baton's to fill with this Mac's other branches.
	pushed := pv.Branches
	if pv.Adopt != nil {
		pushed = []string{base}
	}
	push := func(branches []string) (string, error) {
		args := []string{"push", "--atomic", "forgejo"}
		for _, b := range branches {
			args = append(args, "refs/heads/"+b+":refs/heads/"+b)
		}
		return m.git(ctx, p.Path, args...)
	}
	// Forgejo makes the first branch an empty repo receives its default branch, and of several in one
	// push it may take any: a new repo gets its base branch alone first.
	if pv.Adopt == nil && len(pushed) > 1 && slices.Contains(pushed, base) {
		if out, err := push([]string{base}); err != nil {
			return pv, HomeCloneResponse{}, fmt.Errorf("%w\n%s", err, out)
		}
		pushed = slices.DeleteFunc(slices.Clone(pushed), func(b string) bool { return b == base })
	}
	if out, err := push(pushed); err != nil {
		if pv.Adopt != nil {
			// A rejected push means the repo has commits this Mac lacks (or a
			// protected branch): nothing was pushed (--atomic), nothing is homed.
			return pv, HomeCloneResponse{}, fmt.Errorf("%w\n%s\npushing to the adopted repo %s was refused, so nothing moved; fetch %s and reconcile %s (merge or rebase), then run the move again", err, out, ens.Key, pv.Adopt.Remote, base)
		}
		return pv, HomeCloneResponse{}, fmt.Errorf("%w\n%s", err, out)
	}
	cl, err := m.Server.CloneHome(ctx, ens.Key)
	if err != nil {
		return pv, cl, fmt.Errorf("server clone: %w (the push is done; run the move again to retry the clone)", err)
	}
	if err := setHome(m.DB, p.ID, HomeServer, ens.Key); err != nil {
		return pv, cl, err
	}
	return pv, cl, nil
}
