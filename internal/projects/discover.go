// Package projects discovers projects under the configured roots and keeps
// the project registry in the state database.
package projects

import (
	"context"
	"crypto/sha1" // identifier only, not security relevant
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"baton/internal/config"
)

// Track states stored in projects.track.
const (
	TrackNew     = 0 // discovered, the owner has not decided yet
	TrackTracked = 1 // audited, gated, shown everywhere
	TrackIgnored = 2 // never audited or written
)

// MaxDepth is how many directory levels below a root are searched.
const MaxDepth = 3

// Project is one discovered or registered project.
type Project struct {
	ID, Path, Name, Profile string
	Git, Remote             bool
	Manifests               []string // only filled by Discover; not stored
	Track                   int
	BrainNote               string
}

var manifestGlobs = []string{
	"go.mod", "package.json", "pyproject.toml", "requirements.txt",
	"*.sln", "*.csproj", "Package.swift", "build.gradle*",
}

var scriptGlobs = []string{"*.ps1", "*.sh", "*.py"}

// ID is the first 10 hex chars of sha1 of the cleaned absolute path.
func ID(absPath string) string {
	sum := sha1.Sum([]byte(filepath.Clean(absPath)))
	return hex.EncodeToString(sum[:])[:10]
}

// Discover walks every root to MaxDepth and returns the projects found, in
// root order then walk order. A directory containing .git (dir or file) is a
// project; otherwise one with a manifest; otherwise a root-level directory
// with scripts at its top level. Projects are not descended into.
// Directories whose base name matches an exclude are never descended; if
// they look like a project they are returned with Track=TrackIgnored so the
// registry records them as ignored. Hidden dirs and node_modules are always
// skipped. A missing root is skipped.
func Discover(cfg config.Config) ([]Project, error) {
	var out []Project
	for _, r := range cfg.Roots {
		root, err := filepath.Abs(config.Expand(r.Path))
		if err != nil {
			return nil, fmt.Errorf("root %s: %w", r.Path, err)
		}
		fi, err := os.Stat(root)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("root %s: %w", root, err)
		}
		if !fi.IsDir() {
			return nil, fmt.Errorf("root %s is not a directory", root)
		}
		w := walker{root: root, profile: r.Profile, excludes: cfg.Excludes}
		if err := w.walk(root, 1); err != nil {
			return nil, err
		}
		out = append(out, w.found...)
	}
	return out, nil
}

type walker struct {
	root, profile string
	excludes      []string
	found         []Project
}

func (w *walker) walk(dir string, depth int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if dir == w.root {
			return fmt.Errorf("read root %s: %w", dir, err)
		}
		return nil // unreadable subdir: skip
	}
	for _, e := range entries {
		if !e.IsDir() || alwaysSkipped(e.Name()) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		proj, ok := w.classify(p, depth)
		if excluded(e.Name(), w.excludes) {
			if ok {
				proj.Track = TrackIgnored
				w.found = append(w.found, proj)
			}
			continue
		}
		if ok {
			w.found = append(w.found, proj)
			continue
		}
		if depth < MaxDepth {
			if err := w.walk(p, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// classify reports whether dir is a project and builds it.
func (w *walker) classify(dir string, depth int) (Project, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return Project{}, false
	}
	var git, scripts bool
	var manifests []string
	for _, e := range entries {
		n := e.Name()
		if n == ".git" {
			git = true
			continue
		}
		if e.IsDir() {
			continue
		}
		if matchAny(n, manifestGlobs) {
			manifests = append(manifests, n)
		} else if matchAny(n, scriptGlobs) {
			scripts = true
		}
	}
	if !git && len(manifests) == 0 && (depth != 1 || !scripts) {
		return Project{}, false
	}
	rel, err := filepath.Rel(w.root, dir)
	if err != nil {
		return Project{}, false
	}
	p := Project{
		ID:        ID(dir),
		Path:      dir,
		Name:      filepath.ToSlash(rel),
		Profile:   w.profile,
		Git:       git,
		Manifests: manifests,
	}
	if git {
		p.Remote = hasRemote(dir)
	}
	return p, true
}

// hasRemote reports whether `git remote` lists anything.
func hasRemote(dir string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "remote")
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) != ""
}

func alwaysSkipped(name string) bool {
	return strings.HasPrefix(name, ".") || name == "node_modules"
}

func excluded(name string, globs []string) bool { return matchAny(name, globs) }

func matchAny(name string, globs []string) bool {
	for _, g := range globs {
		if ok, err := path.Match(g, name); err == nil && ok {
			return true
		}
	}
	return false
}
