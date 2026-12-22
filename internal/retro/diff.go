package retro

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"baton/internal/config"
)

// FilePatch is one file's part of a unified diff. Old or New is "" for
// /dev/null. Hunks holds the raw lines from the first @@ line on.
type FilePatch struct {
	Old, New string
	Hunks    []string
}

// ErrBadDiff is returned for text that is not a usable unified diff.
var ErrBadDiff = errors.New("retro: not a valid unified diff")

var hunkRE = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// ParseDiff splits a unified diff into file patches. Hunk line counts are
// honoured, so a removed line that starts with "-- " is not taken for a header.
// A/b prefixes of git diffs are removed.
func ParseDiff(text string) ([]FilePatch, error) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var out []FilePatch
	for i := 0; i < len(lines); {
		if !strings.HasPrefix(lines[i], "--- ") || i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], "+++ ") {
			i++
			continue
		}
		fp := FilePatch{Old: headerPath(lines[i][4:]), New: headerPath(lines[i+1][4:])}
		i += 2
		for i < len(lines) {
			m := hunkRE.FindStringSubmatch(lines[i])
			if m == nil {
				break
			}
			oldN, newN := count(m[2]), count(m[4])
			fp.Hunks = append(fp.Hunks, lines[i])
			i++
			for (oldN > 0 || newN > 0) && i < len(lines) {
				l := lines[i]
				switch {
				case strings.HasPrefix(l, "\\"):
				case strings.HasPrefix(l, "-"):
					oldN--
				case strings.HasPrefix(l, "+"):
					newN--
				case l == "" || strings.HasPrefix(l, " "):
					oldN--
					newN--
					if l == "" {
						l = " "
					}
				default:
					return nil, fmt.Errorf("%w: unexpected line %q in hunk of %s", ErrBadDiff, l, fp.New)
				}
				fp.Hunks = append(fp.Hunks, l)
				i++
			}
			if oldN != 0 || newN != 0 {
				return nil, fmt.Errorf("%w: hunk of %s is shorter than its header", ErrBadDiff, fp.New)
			}
			if i < len(lines) && strings.HasPrefix(lines[i], "\\") {
				fp.Hunks = append(fp.Hunks, lines[i])
				i++
			}
		}
		if len(fp.Hunks) == 0 {
			return nil, fmt.Errorf("%w: no hunks for %s", ErrBadDiff, fp.New)
		}
		if fp.Old == "" && fp.New == "" {
			return nil, fmt.Errorf("%w: both sides are /dev/null", ErrBadDiff)
		}
		out = append(out, fp)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no ---/+++ file headers", ErrBadDiff)
	}
	stripGitPrefixes(out)
	return out, nil
}

func count(s string) int {
	if s == "" {
		return 1
	}
	n, _ := strconv.Atoi(s)
	return n
}

func headerPath(h string) string {
	if i := strings.IndexByte(h, '\t'); i >= 0 {
		h = h[:i]
	}
	h = strings.TrimSpace(h)
	if strings.HasPrefix(h, `"`) {
		if u, err := strconv.Unquote(h); err == nil {
			h = u
		}
	}
	if h == "/dev/null" {
		return ""
	}
	return h
}

// stripGitPrefixes drops a/ and b/ when every non-null side carries them.
func stripGitPrefixes(fps []FilePatch) {
	for _, fp := range fps {
		if (fp.Old != "" && !strings.HasPrefix(fp.Old, "a/")) || (fp.New != "" && !strings.HasPrefix(fp.New, "b/")) {
			return
		}
	}
	for i := range fps {
		fps[i].Old = strings.TrimPrefix(fps[i].Old, "a/")
		fps[i].New = strings.TrimPrefix(fps[i].New, "b/")
	}
}

// Change modes of a resolved file patch.
const (
	modePatch   = "patch"   // apply the hunks to the existing target
	modeCreate  = "create"  // target is new; content from the hunks
	modeReplace = "replace" // hunks applied to the target must give the repo file Source
)

// target is a file patch resolved against the config.
type target struct {
	FilePatch
	Path   string // absolute target path
	Mode   string
	Source string // modeReplace: absolute path of the repo file the hunks must produce
	InRepo bool
}

// resolve finds where a file patch applies. Relative paths are relative to
// the baton repo, ~ is expanded. Rules:
//   - --- /dev/null: create the +++ path.
//   - +++ /dev/null: refused (deleting files is not supported).
//   - same path on both sides: patch it.
//   - different paths and the +++ side is an existing file in the baton repo
//     (a reviewed draft such as kit/proposals/<root>-AGENTS.md): the
//     hunks are applied to the --- path, and only when the result equals the
//     draft byte for byte (checked in prepare), so the diff the owner reviews is
//     exactly what is written.
//   - other renames are refused.
//
// The target must be inside the baton repo (not .git, any case; symlinks
// resolved), or AGENTS.md/CLAUDE.md
// directly in a configured root, or ~/.claude/CLAUDE.md or ~/.codex/AGENTS.md.
func resolve(cfg config.Config, fp FilePatch) (target, error) {
	t := target{FilePatch: fp}
	abs := func(p string) string {
		p = config.Expand(p)
		if !filepath.IsAbs(p) {
			p = filepath.Join(cfg.BatonRepo, p)
		}
		return filepath.Clean(p)
	}
	switch {
	case fp.New == "":
		return t, fmt.Errorf("retro: deleting %s is not supported", fp.Old)
	case fp.Old == "":
		t.Path, t.Mode = abs(fp.New), modeCreate
	case abs(fp.Old) == abs(fp.New):
		t.Path, t.Mode = abs(fp.Old), modePatch
	default:
		src := abs(fp.New)
		if !inside(cfg.BatonRepo, src) || inGitDir(cfg, src) {
			return t, fmt.Errorf("retro: rename %s -> %s is not supported", fp.Old, fp.New)
		}
		if st, err := os.Stat(src); err != nil || !st.Mode().IsRegular() {
			return t, fmt.Errorf("retro: %s -> %s: the new side is not a file in the baton repo", fp.Old, fp.New)
		}
		t.Path, t.Mode, t.Source = abs(fp.Old), modeReplace, src
	}
	t.InRepo = inside(cfg.BatonRepo, t.Path)
	if !t.InRepo && !allowedOutside(cfg, t.Path) {
		return t, fmt.Errorf("retro: %s is outside the kit and the workspace instruction files", t.Path)
	}
	if t.InRepo && inGitDir(cfg, t.Path) {
		return t, fmt.Errorf("retro: %s is inside .git", t.Path)
	}
	return t, nil
}

// inGitDir reports whether a path in the baton repo has a .git component in
// any letter case (APFS is case-insensitive, so .GIT/hooks is .git/hooks).
func inGitDir(cfg config.Config, p string) bool {
	rel, err := filepath.Rel(realish(cfg.BatonRepo), realish(p))
	if err != nil {
		return true
	}
	for _, c := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.EqualFold(c, ".git") {
			return true
		}
	}
	return false
}

// allowedOutside reports whether p, with symlinks resolved, is one of the
// workspace instruction files (also resolved).
func allowedOutside(cfg config.Config, p string) bool {
	h := config.Home()
	ok := []string{filepath.Join(h, ".claude", "CLAUDE.md"), filepath.Join(h, ".codex", "AGENTS.md")}
	for _, r := range cfg.Roots {
		ok = append(ok, filepath.Join(r.Path, "AGENTS.md"), filepath.Join(r.Path, "CLAUDE.md"))
	}
	rp := realish(p)
	for _, o := range ok {
		if realish(o) == rp {
			return true
		}
	}
	return false
}

// realish resolves symlinks in the longest existing prefix of p.
func realish(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for cur := p; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func samePath(a, b string) bool {
	return filepath.Clean(a) == filepath.Clean(b) || realish(a) == realish(b)
}

// inside reports whether p is dir or below it. Both are compared with
// symlinks resolved (longest existing prefix), so a link in the repo that
// points outside does not count as inside.
func inside(dir, p string) bool {
	if dir == "" {
		return false
	}
	rel, err := filepath.Rel(realish(dir), realish(p))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// ErrBadDiffPath is returned for a Diff note outside the proposal folders.
var ErrBadDiffPath = errors.New("retro: Diff note must be kit/proposals/<file> or proposals/<file>")

// DiffPath resolves a Diff note to its file. Only kit/proposals/... (in the
// baton repo) and proposals/... (in the data dir) are allowed; absolute
// paths, ~, .. and anything a symlink takes outside those folders are
// refused. The web API and Apply both use it, so the diff the owner sees is the
// diff that is applied.
func DiffPath(cfg config.Config, note string) (string, error) {
	n := filepath.ToSlash(strings.TrimSpace(note))
	if n == "" || filepath.IsAbs(n) || strings.HasPrefix(n, "~") {
		return "", fmt.Errorf("%w: %q", ErrBadDiffPath, note)
	}
	for _, c := range strings.Split(n, "/") {
		if c == ".." {
			return "", fmt.Errorf("%w: %q", ErrBadDiffPath, note)
		}
	}
	var base, rest string
	switch {
	case strings.HasPrefix(n, "kit/proposals/") && cfg.BatonRepo != "":
		base, rest = filepath.Join(cfg.BatonRepo, "kit", "proposals"), strings.TrimPrefix(n, "kit/proposals/")
	case strings.HasPrefix(n, "proposals/") && cfg.DataDir != "":
		base, rest = filepath.Join(cfg.DataDir, "proposals"), strings.TrimPrefix(n, "proposals/")
	default:
		return "", fmt.Errorf("%w: %q", ErrBadDiffPath, note)
	}
	p := filepath.Join(base, filepath.FromSlash(rest))
	if rest == "" || !inside(base, p) || realish(p) == realish(base) {
		return "", fmt.Errorf("%w: %q", ErrBadDiffPath, note)
	}
	return p, nil
}

// patchText renders the file patch with git-style headers a/<name>, b/<name>.
func (fp FilePatch) patchText(name string) string {
	var b strings.Builder
	if fp.Old == "" {
		b.WriteString("--- /dev/null\n")
	} else {
		b.WriteString("--- a/" + name + "\n")
	}
	b.WriteString("+++ b/" + name + "\n")
	for _, h := range fp.Hunks {
		b.WriteString(h + "\n")
	}
	return b.String()
}
