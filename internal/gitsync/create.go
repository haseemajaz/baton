package gitsync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"baton/internal/gitident"
)

// File is one file of a new project's first commit.
type File struct {
	Path    string // relative, slash separated
	Content []byte
}

// NewProject is a project to create from nothing.
type NewProject struct {
	// Name is the repo and project name: [a-z0-9-], 2 to 40 characters.
	Name  string
	Files []File
	// Message is the first commit's message.
	Message string
}

// CreatedProject is what CreateProject made.
type CreatedProject struct {
	ProjectID string
	Dir       string
	Repo      string // owner/name
	CloneURL  string // SSH, without credentials
	// Warnings: the default branch is not protected, or could not be checked.
	Warnings []string
}

// Errors of CreateProject.
var (
	ErrBadName    = errors.New("gitsync: a project name is 2 to 40 characters of a-z, 0-9 and -")
	ErrRepoExists = errors.New("gitsync: that repo already exists in Forgejo; adopt it from the Projects view instead")
	ErrDirExists  = errors.New("gitsync: that directory already exists and is not an unfinished new project")
)

var newNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}[a-z0-9]$`)

// CreateProject creates the private Forgejo repo <owner>/<name>, a local repo
// for it under repos_dir, one commit with the files (as the git identity of
// internal/gitident), pushes main over SSH (fast-forward, never forced) and
// registers it like a moved project (tracked, server-homed, agents held). The
// default branch's protection is checked last and reported as warnings.
//
// A run that failed half-way (Forgejo repo or local directory made, push or
// registration not done) is resumed by the next call: nothing is deleted. A
// name or directory that belongs to an existing project, a directory that is
// not exactly this create's own unfinished attempt (see ownedAttempt), and a
// Forgejo repo that already has a main branch other than this attempt's commit
// are refused before any file is written or remote added.
func (r *Repos) CreateProject(ctx context.Context, np NewProject) (CreatedProject, error) {
	if !newNameRE.MatchString(np.Name) || strings.Contains(np.Name, "--") {
		return CreatedProject{}, ErrBadName
	}
	if len(np.Files) == 0 || strings.TrimSpace(np.Message) == "" {
		return CreatedProject{}, errors.New("gitsync: a new project needs files and a commit message")
	}
	for _, f := range np.Files {
		if err := checkRelPath(f.Path); err != nil {
			return CreatedProject{}, err
		}
	}
	s := r.Syncer
	f, err := r.Forgejo()
	if err != nil {
		return CreatedProject{}, fmt.Errorf("forgejo: %w", err)
	}
	dir := s.RepoDir(np.Name)
	if err := r.refuseKnownProject(np.Name, dir); err != nil {
		return CreatedProject{}, err
	}
	_, statErr := os.Stat(dir)
	dirExists := statErr == nil
	exists, err := f.RepoExists(ctx, np.Name)
	if err != nil {
		return CreatedProject{}, err
	}
	if exists && !dirExists {
		return CreatedProject{}, ErrRepoExists
	}
	// Whatever is already in dir must be this create's own earlier, unfinished attempt: nothing of
	// anybody else's is touched, and no remote is added to a repo this function did not make.
	var head string
	if dirExists {
		if head, err = s.ownedAttempt(ctx, dir, np); err != nil {
			return CreatedProject{}, err
		}
	} else {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return CreatedProject{}, fmt.Errorf("gitsync: create %s: %w", np.Name, err)
		}
		if _, err := s.git(ctx, dir, "init", "--quiet", "--initial-branch=main"); err != nil {
			return CreatedProject{}, fmt.Errorf("gitsync: create %s: %w", np.Name, err)
		}
	}
	// The identity is resolved before anything is made on Forgejo.
	id, err := gitident.Resolve(ctx, s.Cfg.Git, dir)
	if err != nil {
		return CreatedProject{}, fmt.Errorf("gitsync: create %s: %w", np.Name, err)
	}
	cloneURL, err := f.EnsureRepo(ctx, np.Name)
	if err != nil {
		return CreatedProject{}, err
	}
	if got, err := s.git(ctx, dir, "remote", "get-url", Remote); err != nil {
		if _, err := s.git(ctx, dir, "remote", "add", Remote, cloneURL); err != nil {
			return CreatedProject{}, fmt.Errorf("gitsync: create %s: %w", np.Name, err)
		}
	} else if got != cloneURL {
		return CreatedProject{}, fmt.Errorf("%w: its %s remote is %q, not %q", ErrDirExists, Remote, got, cloneURL)
	}
	// Forgejo's main is acceptable only when it is this attempt's own commit (a create whose push
	// worked and whose registration did not).
	pushed := false
	if out, err := s.git(ctx, dir, "ls-remote", "--heads", Remote, "refs/heads/main"); err != nil {
		return CreatedProject{}, fmt.Errorf("gitsync: create %s: %w", np.Name, err)
	} else if out != "" {
		if head == "" || strings.Fields(out)[0] != head {
			return CreatedProject{}, fmt.Errorf("%w: Forgejo already has a main branch", ErrDirExists)
		}
		pushed = true
	}
	if !pushed {
		for _, file := range np.Files {
			abs := filepath.Join(dir, filepath.FromSlash(file.Path))
			if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
				return CreatedProject{}, fmt.Errorf("gitsync: create %s: %w", np.Name, err)
			}
			if err := os.WriteFile(abs, file.Content, 0o644); err != nil {
				return CreatedProject{}, fmt.Errorf("gitsync: create %s: %w", np.Name, err)
			}
		}
		if _, err := s.git(ctx, dir, "add", "-A"); err != nil {
			return CreatedProject{}, fmt.Errorf("gitsync: create %s: %w", np.Name, err)
		}
		// One commit, always: a retry before the push rewrites it, so the files are committed, never left staged.
		args := append(id.Args(), "commit", "--quiet", "-m", np.Message)
		if head != "" {
			args = append(args, "--amend", "--reset-author", "--allow-empty")
		}
		if _, err := s.git(ctx, dir, args...); err != nil {
			return CreatedProject{}, fmt.Errorf("gitsync: create %s: %w", np.Name, err)
		}
		if err := s.push(ctx, dir, "main"); err != nil {
			return CreatedProject{}, err
		}
	}
	pid, err := r.CloneProject(ctx, f.Owner, np.Name, cloneURL)
	if err != nil {
		return CreatedProject{}, err
	}
	out := CreatedProject{ProjectID: pid, Dir: dir, Repo: f.Owner + "/" + np.Name, CloneURL: cloneURL,
		Warnings: r.ProtectionWarnings(ctx, f.Owner, np.Name)}
	if pushed {
		out.Warnings = append(out.Warnings, "An earlier attempt had already pushed this repository; its files were kept as they are.")
	}
	return out, nil
}

// refuseKnownProject refuses a name that a project already has (any case) and a directory that
// holds a project already homed on this server. A row at dir without a project_home row is a
// registration that failed half-way: ownedAttempt decides whether it is ours.
func (r *Repos) refuseKnownProject(name, dir string) error {
	s := r.Syncer
	var n int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM projects WHERE name = ? COLLATE NOCASE AND LOWER(path) != LOWER(?)`, name, dir).Scan(&n); err != nil {
		return fmt.Errorf("gitsync: create %s: %w", name, err)
	} else if n > 0 {
		return fmt.Errorf("%w: a project named %s already exists", ErrDirExists, name)
	}
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM projects p JOIN project_home h ON h.project_id = p.id WHERE LOWER(p.path) = LOWER(?)`, dir).Scan(&n); err != nil {
		return fmt.Errorf("gitsync: create %s: %w", name, err)
	} else if n > 0 {
		return fmt.Errorf("%w: %s is already a project", ErrDirExists, dir)
	}
	return nil
}

// ownedAttempt reports whether dir holds nothing but an unfinished earlier create of np and returns
// its commit ("" before the first commit). Owned means: a git repo on main whose only refs are
// main (and forgejo/main) and which is either empty apart from files of this create, or one clean
// commit with this create's message.
func (s *Syncer) ownedAttempt(ctx context.Context, dir string, np NewProject) (string, error) {
	notOurs := func(why string) (string, error) {
		return "", fmt.Errorf("%w: %s", ErrDirExists, why)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return notOurs("it is not a git repository of an unfinished new project")
	}
	if br, err := s.git(ctx, dir, "symbolic-ref", "--quiet", "HEAD"); err != nil || br != "refs/heads/main" {
		return notOurs("its HEAD is not main")
	}
	refs, err := s.git(ctx, dir, "for-each-ref", "--format=%(refname)")
	if err != nil {
		return notOurs("its refs cannot be read")
	}
	for _, ref := range strings.Fields(refs) {
		if ref != "refs/heads/main" && ref != "refs/remotes/"+Remote+"/main" {
			return notOurs("it has other branches or tags (" + ref + ")")
		}
	}
	head, err := s.git(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil { // no commit yet
		if refs != "" {
			return notOurs("it has refs but no commit on main")
		}
		want := map[string]bool{}
		for _, f := range np.Files {
			want[f.Path] = true
		}
		var stray string
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil || stray != "" {
				return nil
			}
			rel, rerr := filepath.Rel(dir, p)
			if rerr != nil || rel == "." {
				return nil
			}
			rel = filepath.ToSlash(rel)
			if rel == ".git" {
				return fs.SkipDir
			}
			if !d.IsDir() && !want[rel] {
				stray = rel
			}
			return nil
		})
		if stray != "" {
			return notOurs("it already holds " + stray)
		}
		return "", nil
	}
	if n, err := s.git(ctx, dir, "rev-list", "--count", "HEAD"); err != nil || n != "1" {
		return notOurs("it has more than one commit")
	}
	if msg, err := s.git(ctx, dir, "log", "-1", "--format=%B", "HEAD"); err != nil || strings.TrimSpace(msg) != strings.TrimSpace(np.Message) {
		return notOurs("its commit is not this create's")
	}
	if st, err := s.git(ctx, dir, "status", "--porcelain"); err != nil || st != "" {
		return notOurs("it has uncommitted changes")
	}
	// The single commit must hold nothing but this create's own files: anyone's extra file in it
	// (a repo made by hand with the same message) is not ours to amend or adopt.
	tree, err := s.git(ctx, dir, "ls-tree", "-r", "--name-only", "HEAD")
	if err != nil {
		return notOurs("its tree cannot be read")
	}
	own := map[string]bool{}
	for _, f := range np.Files {
		own[f.Path] = true
	}
	for _, name := range strings.Split(tree, "\n") {
		if name != "" && !own[name] {
			return notOurs("its commit holds " + name + ", which is not a file of this create")
		}
	}
	return head, nil
}

// checkRelPath refuses a file path that is absolute, climbs out, or touches .git.
func checkRelPath(p string) error {
	c := path.Clean(p)
	if p == "" || path.IsAbs(p) || c != p || strings.HasPrefix(c, "../") || c == ".." || strings.ContainsAny(p, "\x00\\") {
		return fmt.Errorf("gitsync: bad file path %q", p)
	}
	for _, seg := range strings.Split(c, "/") {
		if strings.EqualFold(seg, ".git") {
			return fmt.Errorf("gitsync: bad file path %q", p)
		}
	}
	return nil
}
