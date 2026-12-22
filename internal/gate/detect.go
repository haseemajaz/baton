package gate

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Project types, in the order Detect reports them.
const (
	TypeGo         = "go"
	TypePython     = "python"
	TypeTS         = "ts"
	TypePowerShell = "powershell"
	TypeShell      = "shell"
)

var typeOrder = []string{TypeGo, TypePython, TypeTS, TypePowerShell, TypeShell}

// markers name the file that makes a directory a unit of a type.
var markers = map[string]string{TypeGo: "go.mod", TypePython: "pyproject.toml", TypeTS: "package.json"}

// skipDirs are never searched for units or files.
var skipDirs = map[string]bool{
	".git": true, "node_modules": true, "vendor": true, ".venv": true, "venv": true,
	"dist": true, "build": true, "testdata": true, "__pycache__": true, ".next": true,
}

// unit is one checkable part of a project: a type rooted in a directory.
type unit struct {
	Type string
	Dir  string // relative to the project root, slash-separated, "" = root
}

// Detect returns the project types found under root: go (go.mod),
// python (pyproject.toml), ts (package.json) at the root or one level down,
// powershell (*.ps1, *.psm1) and shell (*.sh, *.bash, *.zsh) anywhere.
func Detect(root string) []string {
	seen := map[string]bool{}
	for _, u := range units(root, listFiles(root, true)) {
		seen[u.Type] = true
	}
	var out []string
	for _, t := range typeOrder {
		if seen[t] {
			out = append(out, t)
		}
	}
	return out
}

func units(root string, files []string) []unit {
	dirs := []string{""}
	if entries, err := os.ReadDir(root); err == nil {
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && !skipDirs[e.Name()] {
				dirs = append(dirs, e.Name())
			}
		}
	}
	var out []unit
	for _, t := range []string{TypeGo, TypePython, TypeTS} {
		for _, d := range dirs {
			if fileExists(filepath.Join(root, d, markers[t])) {
				out = append(out, unit{Type: t, Dir: d})
			}
		}
	}
	if len(filterExt(files, psExts...)) > 0 {
		out = append(out, unit{Type: TypePowerShell})
	}
	if len(filterExt(files, shellExts...)) > 0 || len(filterExt(files, ".zsh")) > 0 {
		out = append(out, unit{Type: TypeShell})
	}
	return out
}

var (
	goExts    = []string{".go"}
	pyExts    = []string{".py"}
	tsExts    = []string{".ts", ".tsx", ".mts", ".cts"}
	lintExts  = []string{".js", ".jsx", ".mjs", ".cjs", ".ts", ".tsx", ".mts", ".cts", ".vue", ".svelte"}
	psExts    = []string{".ps1", ".psm1"}
	shellExts = []string{".sh", ".bash"}
)

// StagedFiles lists files added, copied, modified or renamed in the index,
// relative to root.
func StagedFiles(root string) ([]string, error) {
	out, err := git(root, "diff", "--cached", "--name-only", "--diff-filter=ACMR", "--relative", "-z")
	if err != nil {
		return nil, err
	}
	return splitNUL(out), nil
}

// listFiles returns the project's files relative to root, slash-separated:
// tracked files (plus untracked, non-ignored ones when withUntracked) in a git
// repo, otherwise a walk that skips skipDirs.
func listFiles(root string, withUntracked bool) []string {
	args := []string{"ls-files", "-z", "--cached"}
	if withUntracked {
		args = append(args, "--others", "--exclude-standard")
	}
	if out, err := git(root, args...); err == nil {
		files := splitNUL(out)
		slices.Sort(files)
		return slices.Compact(files)
	}
	var files []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if rel, err := filepath.Rel(root, p); err == nil && len(files) < 50000 {
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	return files
}

func git(dir string, args ...string) (string, error) { return gitWith(dir, nil, args...) }

// gitWith is git with extra environment entries (nil = the process environment as it is).
func gitWith(dir string, env []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", &gitError{args: args, err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	return string(out), nil
}

type gitError struct {
	args   []string
	err    error
	stderr string
}

func (e *gitError) Error() string {
	return "gate: git " + strings.Join(e.args, " ") + ": " + e.err.Error() + ": " + e.stderr
}

func (e *gitError) Unwrap() error { return e.err }

func hasHead(root string) bool {
	_, err := git(root, "rev-parse", "--verify", "-q", "HEAD")
	return err == nil
}

func isGitRepo(root string) bool {
	_, err := git(root, "rev-parse", "--git-dir")
	return err == nil
}

func splitNUL(s string) []string {
	var out []string
	for _, f := range strings.Split(s, "\x00") {
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

// filterExt keeps files with one of exts, outside skipDirs.
func filterExt(files []string, exts ...string) []string {
	var out []string
	for _, f := range files {
		if slices.Contains(exts, strings.ToLower(path.Ext(f))) && !inSkipDir(f) {
			out = append(out, f)
		}
	}
	return out
}

func inSkipDir(f string) bool {
	parts := strings.Split(f, "/")
	for _, p := range parts[:len(parts)-1] {
		if skipDirs[p] {
			return true
		}
	}
	return false
}

// inUnit returns the files under dir, relative to dir.
func inUnit(files []string, dir string) []string {
	if dir == "" {
		return files
	}
	var out []string
	for _, f := range files {
		if rest, ok := strings.CutPrefix(f, dir+"/"); ok {
			out = append(out, rest)
		}
	}
	return out
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}
