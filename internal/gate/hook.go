package gate

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// HookScript is baton's pre-commit hook template (kept identical to
// kit/hooks/pre-commit). InstallHook fills in baton_bin; see renderHook.
// The hook runs a chained pre-existing hook first and fails safe without
// baton: it then runs gitleaks directly if available.
const HookScript = `#!/bin/sh
# baton-managed pre-commit hook. Installed by "baton init"; uninstalling restores the chained hook.
# A hook that existed before baton is kept as baton-chained/pre-commit and runs first
# (same file name, so hooks that dispatch on "$(basename "$0")" keep working).
# baton_bin is the absolute baton path set at install time; PATH is only the fallback
# because GUI git clients often run hooks with a minimal PATH.
baton_bin=''
chained="$(dirname "$0")/baton-chained/pre-commit"
if [ -x "$chained" ]; then
  "$chained" "$@" || exit $?
fi
if [ -n "$baton_bin" ] && [ -x "$baton_bin" ]; then
  exec "$baton_bin" check --staged --hook
fi
if command -v baton >/dev/null 2>&1; then
  exec baton check --staged --hook
fi
echo "pre-commit: WARNING: baton not found${baton_bin:+ at $baton_bin} or on PATH; baton checks (TLS, policy) skipped" >&2
if command -v gitleaks >/dev/null 2>&1; then
  echo "pre-commit: running gitleaks directly" >&2
  if gitleaks git --help >/dev/null 2>&1; then
    exec gitleaks git --pre-commit --staged --redact --no-banner .
  fi
  exec gitleaks protect --staged --redact --no-banner
fi
echo "pre-commit: WARNING: gitleaks not found either; this commit is NOT checked for secrets" >&2
exit 0
`

// hookMarker identifies baton's hook.
const hookMarker = "# baton-managed pre-commit hook."

// batonBinLine is the template line renderHook replaces.
const batonBinLine = "baton_bin=''\n"

// ChainedHookName is where a pre-existing pre-commit hook is kept, relative
// to the hooks directory. Its file name stays "pre-commit".
const ChainedHookName = "baton-chained/pre-commit"

// legacyChainedName is where baton versions before the baton-chained
// directory kept the original hook; it is migrated on install.
const legacyChainedName = "pre-commit.baton-chained"

// ErrHookConflict: a foreign pre-commit hook and a chained hook both exist,
// so installing would lose one of them.
var ErrHookConflict = errors.New("gate: foreign pre-commit hook present and a chained hook already exists")

// ErrHooksPathSet: core.hooksPath points outside the repo's git directory
// (a shared global dir or tracked hooks like .githooks or .husky/_), where
// baton must not rename or rewrite files.
var ErrHooksPathSet = errors.New("gate: core.hooksPath points outside .git; hook not installed")

// executable is os.Executable, replaceable in tests.
var executable = os.Executable

// batonPath returns the absolute path of the running baton binary, or "" when
// the running program is not baton (tests, other tools embedding gate).
func batonPath() string {
	p, err := executable()
	if err != nil || filepath.Base(p) != "baton" || !filepath.IsAbs(p) {
		return ""
	}
	return p
}

// shQuote quotes s for POSIX sh.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// renderHook returns HookScript with baton_bin set to bin ("" = PATH only).
func renderHook(bin string) string {
	return strings.Replace(HookScript, batonBinLine, "baton_bin="+shQuote(bin)+"\n", 1)
}

// resolveHooksDir returns the hooks directory for the repo containing root
// and whether it comes from core.hooksPath (relative values resolve against
// the work tree root).
func resolveHooksDir(root string) (string, bool, error) {
	if hp, err := git(root, "config", "--get", "core.hooksPath"); err == nil {
		hp = strings.TrimSpace(hp)
		if hp != "" {
			if rest, ok := strings.CutPrefix(hp, "~/"); ok {
				home, herr := os.UserHomeDir()
				if herr != nil {
					return "", true, fmt.Errorf("gate: core.hooksPath: %w", herr)
				}
				hp = filepath.Join(home, rest)
			}
			if !filepath.IsAbs(hp) {
				top, terr := git(root, "rev-parse", "--show-toplevel")
				if terr != nil {
					return "", true, terr
				}
				hp = filepath.Join(strings.TrimSpace(top), hp)
			}
			return filepath.Clean(hp), true, nil
		}
	}
	// --git-path honours worktrees (hooks live in the common dir).
	gp, err := git(root, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(gp), false, nil
}

// HookPath returns the pre-commit hook path for the repo containing root,
// honouring core.hooksPath.
func HookPath(root string) (string, error) {
	dir, _, err := resolveHooksDir(root)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "pre-commit"), nil
}

// realPath resolves symlinks in the longest existing prefix of p.
func realPath(p string) string {
	p = filepath.Clean(p)
	var rest []string
	for {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(append([]string{r}, rest...)...)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return filepath.Join(append([]string{p}, rest...)...)
		}
		rest = append([]string{filepath.Base(p)}, rest...)
		p = parent
	}
}

// insideGitDir reports whether dir lies inside the repo's git common dir.
func insideGitDir(root, dir string) (bool, error) {
	gd, err := git(root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return false, err
	}
	rel, err := filepath.Rel(realPath(strings.TrimSpace(gd)), realPath(dir))
	if err != nil {
		return false, nil
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)), nil
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// moveHook renames src to dst, creating dst's directory. A relative symlink
// is recreated so that it still points at the same file from dst's directory.
func moveHook(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink == 0 {
		return os.Rename(src, dst)
	}
	target, err := os.Readlink(src)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(target) {
		if target, err = filepath.Rel(filepath.Dir(dst), filepath.Join(filepath.Dir(src), target)); err != nil {
			return err
		}
	}
	if err := os.Symlink(target, dst); err != nil {
		return err
	}
	return os.Remove(src)
}

func isBatonHook(p string) bool {
	b, err := os.ReadFile(p)
	return err == nil && strings.Contains(string(b), hookMarker)
}

// HookInstalled reports whether baton's hook is the repo's pre-commit hook.
func HookInstalled(root string) bool {
	p, err := HookPath(root)
	return err == nil && isBatonHook(p)
}

// InstallHook installs baton's pre-commit hook. A foreign hook is moved to
// baton-chained/pre-commit and runs first. Reinstalling refreshes the script.
// If core.hooksPath points outside the repo's git directory it refuses with
// ErrHooksPathSet instead of touching shared or tracked hooks.
func InstallHook(root string) error {
	dir, custom, err := resolveHooksDir(root)
	if err != nil {
		return err
	}
	if custom {
		inside, err := insideGitDir(root, dir)
		if err != nil {
			return err
		}
		if !inside {
			return fmt.Errorf("%w: core.hooksPath is %s (shared or tracked hooks), which baton will not modify; "+
				"add the line `baton check --staged --hook || exit $?` to %s yourself, "+
				"or unset core.hooksPath and run baton init again",
				ErrHooksPathSet, dir, filepath.Join(dir, "pre-commit"))
		}
	}
	p := filepath.Join(dir, "pre-commit")
	chained := filepath.Join(dir, ChainedHookName)
	legacy := filepath.Join(dir, legacyChainedName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("gate: install hook: %w", err)
	}
	if exists(legacy) {
		if exists(chained) {
			return fmt.Errorf("%w: %s and %s", ErrHookConflict, legacy, chained)
		}
		if err := moveHook(legacy, chained); err != nil {
			return fmt.Errorf("gate: install hook: %w", err)
		}
	}
	if _, err := os.Lstat(p); err == nil && !isBatonHook(p) {
		if exists(chained) {
			return fmt.Errorf("%w: %s and %s", ErrHookConflict, p, chained)
		}
		if err := moveHook(p, chained); err != nil {
			return fmt.Errorf("gate: install hook: %w", err)
		}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("gate: install hook: %w", err)
	}
	return writeAtomic(p, []byte(renderHook(batonPath())), 0o755)
}

// UninstallHook removes baton's hook and restores a chained hook. A foreign
// hook is left alone.
func UninstallHook(root string) error {
	p, err := HookPath(root)
	if err != nil {
		return err
	}
	dir := filepath.Dir(p)
	_, perr := os.Lstat(p)
	switch {
	case perr == nil && !isBatonHook(p):
		return nil
	case perr != nil && !errors.Is(perr, fs.ErrNotExist):
		return fmt.Errorf("gate: uninstall hook: %w", perr)
	}
	for _, c := range []string{filepath.Join(dir, ChainedHookName), filepath.Join(dir, legacyChainedName)} {
		if !exists(c) {
			continue
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("gate: uninstall hook: %w", err)
		}
		if err := moveHook(c, p); err != nil {
			return fmt.Errorf("gate: uninstall hook: %w", err)
		}
		_ = os.Remove(filepath.Join(dir, filepath.Dir(ChainedHookName))) // only if empty
		return nil
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("gate: uninstall hook: %w", err)
	}
	return nil
}
