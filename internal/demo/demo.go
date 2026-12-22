// Package demo creates the sample project of `baton demo` and registers it, so a new user sees a
// board with a decision, ready, in-progress, blocked and done items without touching a real
// project. Nothing here starts an agent: the sample backlog has no Ready item owned by @agent
// (TestSampleBacklog), and the dispatcher starts only those.
//
// The demo lives outside every configured root, on purpose, and never touches a project that is
// already registered: Prepare refuses a folder under a root, a folder that belongs to a registered
// project, a symbolic link, a folder that is not empty and not the sample, and a second project
// named like the sample.
package demo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	sample "baton/examples/demo"
	"baton/internal/config"
	"baton/internal/gitenv"
	"baton/internal/projects"
	"baton/internal/state"
)

// Name is the sample project's name in the UI and the CLI.
const Name = "baton-demo"

// Marker is the file the sample project carries (written from the embedded template), with a
// version. Only a folder that has it, and a .git, is treated as an earlier sample.
const (
	Marker       = ".baton-demo"
	markerPrefix = "baton-demo "
)

// Result says what Prepare did.
type Result struct {
	Dir     string
	Created bool // false: the folder already held the sample project and was left as it is
	// Existing is the registry entry the sample already had (left exactly as it was, including
	// an ignored state); nil when Prepare registered it.
	Existing *projects.Project
}

// Prepare checks that dir is a safe place for the sample, writes the sample there (unless it is
// already there) and registers it as a tracked project. roots are the configured project roots.
// Nothing is written when a check fails. Registering never overwrites or re-tracks an existing
// registry entry.
func Prepare(db *state.DB, roots []config.Root, dir string) (Result, error) {
	real, err := resolveDir(dir)
	if err != nil {
		return Result{}, err
	}
	if err := checkRoots(roots, real); err != nil {
		return Result{}, err
	}
	list, err := projects.List(db, projects.Filter{})
	if err != nil {
		return Result{}, err
	}
	existing, err := checkRegistry(list, real)
	if err != nil {
		return Result{}, err
	}
	created, err := create(real)
	if err != nil {
		return Result{}, err
	}
	res := Result{Dir: real, Created: created, Existing: existing}
	if existing == nil {
		p := projects.Project{ID: projects.ID(real), Path: real, Name: Name, Profile: "private", Git: true, Track: projects.TrackTracked}
		if _, err := projects.Sync(db, []projects.Project{p}); err != nil {
			return Result{}, err
		}
	}
	return res, nil
}

// resolveDir makes dir absolute and resolves the symbolic links of its parents. A dir that is
// itself a symbolic link is refused: the sample would be written wherever it points.
func resolveDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("demo: %w", err)
	}
	if fi, err := os.Lstat(abs); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("demo: %s is a symbolic link; give the real folder with --dir", abs)
	}
	return resolveExisting(abs), nil
}

// resolveExisting resolves the symbolic links of the longest existing prefix of path.
func resolveExisting(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for cur := path; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return path
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func within(dir, root string) bool {
	return dir == root || strings.HasPrefix(dir, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator))
}

// checkRoots refuses a folder under a configured root: a scan would then find the sample as a
// project of that root (new, untracked, under that root's profile) next to the registered one.
func checkRoots(roots []config.Root, dir string) error {
	for _, r := range roots {
		root, err := filepath.Abs(config.Expand(r.Path))
		if err != nil {
			continue
		}
		if within(dir, resolveExisting(root)) {
			return fmt.Errorf("demo: %s is inside the configured root %s; the sample lives outside your roots, choose another folder with --dir", dir, r.Path)
		}
	}
	return nil
}

// checkRegistry refuses a folder that already belongs to a registered project (it or a project
// above it), and a second project named like the sample. It returns the sample's own entry when
// the folder is already registered as the sample.
func checkRegistry(list []projects.Project, dir string) (*projects.Project, error) {
	if p, ok := projects.ForPathIn(list, dir); ok {
		if p.Name == Name && resolveExisting(p.Path) == dir {
			return &p, nil
		}
		return nil, fmt.Errorf("demo: %s already belongs to the project %s (%s); choose another folder with --dir", dir, p.Name, p.Path)
	}
	for _, p := range list {
		if p.Name == Name {
			return nil, fmt.Errorf("demo: a project named %s is already registered at %s; use that one (open the board), or run `baton demo --dir %s` to bring it back", Name, p.Path, p.Path)
		}
	}
	return nil, nil
}

// create writes the sample into dir. A folder that holds a sample made by an earlier run is kept
// untouched; any other non-empty folder is refused, so nothing is ever overwritten.
func create(dir string) (bool, error) {
	switch entries, err := os.ReadDir(dir); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, fmt.Errorf("demo: %w", err)
	case len(entries) > 0:
		if isSample(dir) {
			return false, nil
		}
		return false, fmt.Errorf("demo: %s is not empty and is not the sample project; choose another folder with --dir", dir)
	}
	if err := copyTree(dir); err != nil {
		return false, err
	}
	if err := gitInit(dir); err != nil {
		return false, err
	}
	return true, nil
}

// isSample reports whether dir is a sample project made by an earlier run: a git repository with
// the marker file the sample writes.
func isSample(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return false
	}
	b, err := os.ReadFile(filepath.Join(dir, Marker))
	return err == nil && strings.HasPrefix(string(b), markerPrefix)
}

func copyTree(dir string) error {
	return fs.WalkDir(sample.Project, sample.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(sample.Root, p)
		dst := filepath.Join(dir, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		b, err := fs.ReadFile(sample.Project, p)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, b, 0o644)
	})
}

// gitInit makes dir a repository with the sample's first commit. The identity is local to the
// repository; the user's signing and hook settings are switched off for this one commit so the
// demo cannot fail on them.
func gitInit(dir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"config", "user.name", "Baton Demo"},
		{"config", "user.email", "demo@baton.invalid"},
		{"add", "-A"},
		{"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "Initial sample project"},
	} {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = gitenv.Environ()
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("demo: git %s: %w: %s", args[0], err, out)
		}
	}
	return nil
}
