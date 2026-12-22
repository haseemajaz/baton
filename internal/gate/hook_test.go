package gate

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const gitleaksHook = `#!/bin/sh
# Workspace standard (AGENTS.md section 6): block commits that contain secrets.
if ! command -v gitleaks >/dev/null 2>&1; then
  echo "pre-commit: gitleaks not installed (brew install gitleaks); refusing to commit unchecked." >&2
  exit 1
fi
exec gitleaks git --pre-commit --staged --redact --no-banner .
`

func hooksDir(t *testing.T, root string) string {
	t.Helper()
	p, err := HookPath(root)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(p)
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInitChainsExistingHook(t *testing.T) {
	root := newRepo(t)
	dir := hooksDir(t, root)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pre-commit"), []byte(gitleaksHook), 0o755); err != nil {
		t.Fatal(err)
	}
	if HookInstalled(root) {
		t.Fatal("foreign hook reported as baton's")
	}
	for range 2 { // second install must not chain baton's own hook
		if err := InstallHook(root); err != nil {
			t.Fatal(err)
		}
	}
	if !HookInstalled(root) {
		t.Fatal("hook not installed")
	}
	if got := readFile(t, filepath.Join(dir, "pre-commit")); got != renderHook("") {
		t.Fatalf("pre-commit = %q", got)
	}
	if got := readFile(t, filepath.Join(dir, ChainedHookName)); got != gitleaksHook {
		t.Fatalf("chained = %q", got)
	}
	st, err := os.Stat(filepath.Join(dir, "pre-commit"))
	if err != nil || st.Mode().Perm()&0o111 == 0 {
		t.Fatalf("hook not executable: %v %v", st.Mode(), err)
	}
	// A foreign hook written over baton's while a chained hook exists: refuse instead of losing either.
	if err := os.WriteFile(filepath.Join(dir, "pre-commit"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := InstallHook(root); !errors.Is(err, ErrHookConflict) {
		t.Fatalf("InstallHook over foreign hook with chained present = %v", err)
	}
}

func TestInstallHookFresh(t *testing.T) {
	root := newRepo(t)
	if err := InstallHook(root); err != nil {
		t.Fatal(err)
	}
	dir := hooksDir(t, root)
	if _, err := os.Stat(filepath.Join(dir, ChainedHookName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("chained hook created without an original: %v", err)
	}
	if err := UninstallHook(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pre-commit")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hook left after uninstall: %v", err)
	}
	if err := UninstallHook(root); err != nil {
		t.Fatalf("second uninstall: %v", err)
	}
}

func TestUninstallRestoresHook(t *testing.T) {
	root := newRepo(t)
	dir := hooksDir(t, root)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	orig := filepath.Join(dir, "pre-commit")
	if err := os.WriteFile(orig, []byte(gitleaksHook), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := InstallHook(root); err != nil {
		t.Fatal(err)
	}
	if err := UninstallHook(root); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, orig); got != gitleaksHook {
		t.Fatalf("restored = %q", got)
	}
	st, _ := os.Stat(orig)
	if st.Mode().Perm() != 0o750 {
		t.Fatalf("mode = %v", st.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(dir, ChainedHookName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("chained file left behind")
	}
	if HookInstalled(root) {
		t.Fatal("still installed")
	}
	// Uninstall never touches a foreign hook.
	if err := UninstallHook(root); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, orig); got != gitleaksHook {
		t.Fatal("foreign hook modified")
	}
}

func TestHooksPathOutsideGitDirRefused(t *testing.T) {
	tests := []struct {
		name   string
		config func(root string) string
		dir    func(root string) string
	}{
		{"relative .githooks", func(string) string { return ".githooks" }, func(root string) string { return filepath.Join(root, ".githooks") }},
		{"husky", func(string) string { return ".husky/_" }, func(root string) string { return filepath.Join(root, ".husky", "_") }},
		{"global shared dir", func(root string) string { return filepath.Join(filepath.Dir(root), "shared-hooks") }, func(root string) string { return filepath.Join(filepath.Dir(root), "shared-hooks") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newRepo(t)
			runGit(t, root, "config", "core.hooksPath", tt.config(root))
			dir := tt.dir(root)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "pre-commit"), []byte(gitleaksHook), 0o755); err != nil {
				t.Fatal(err)
			}
			err := InstallHook(root)
			if !errors.Is(err, ErrHooksPathSet) {
				t.Fatalf("InstallHook = %v, want ErrHooksPathSet", err)
			}
			if !strings.Contains(err.Error(), "baton check --staged --hook") || !strings.Contains(err.Error(), dir) {
				t.Fatalf("error lacks manual instructions: %v", err)
			}
			entries, rerr := os.ReadDir(dir)
			if rerr != nil || len(entries) != 1 {
				t.Fatalf("hooks dir changed: %v %v", entries, rerr)
			}
			if got := readFile(t, filepath.Join(dir, "pre-commit")); got != gitleaksHook {
				t.Fatal("foreign hook modified")
			}
			if HookInstalled(root) {
				t.Fatal("HookInstalled true")
			}
		})
	}
}

func TestHooksPathInsideGitDirAllowed(t *testing.T) {
	tests := []struct {
		name   string
		config func(root string) string
	}{
		{"relative", func(string) string { return ".git/my-hooks" }},
		{"absolute", func(root string) string { return filepath.Join(root, ".git", "abs-hooks") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newRepo(t)
			runGit(t, root, "config", "core.hooksPath", tt.config(root))
			// Install from a subdirectory: the relative hooksPath still resolves against the repo root.
			sub := filepath.Join(root, "sub")
			if err := os.MkdirAll(sub, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := InstallHook(sub); err != nil {
				t.Fatal(err)
			}
			want := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(tt.config(root), root)), "pre-commit")
			if got := readFile(t, want); got != renderHook("") {
				t.Fatalf("%s = %q", want, got)
			}
			if _, err := os.Stat(filepath.Join(root, ".git", "hooks", "pre-commit")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("hook written to .git/hooks despite core.hooksPath")
			}
			if !HookInstalled(root) {
				t.Fatal("HookInstalled false")
			}
		})
	}
}

// fakeBin writes an executable script named name into dir.
func fakeBin(t *testing.T, dir, name, script string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func withExecutable(t *testing.T, p string) {
	t.Helper()
	old := executable
	executable = func() (string, error) { return p, nil }
	t.Cleanup(func() { executable = old })
}

func runHook(t *testing.T, root, path string) (int, string) {
	t.Helper()
	cmd := exec.Command(filepath.Join(hooksDir(t, root), "pre-commit"))
	cmd.Dir = root
	cmd.Env = []string{"PATH=" + path, "HOME=" + t.TempDir()}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), stderr.String()
	} else if err != nil {
		t.Fatal(err)
	}
	return 0, stderr.String()
}

func TestHookCallsAbsoluteBaton(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	dir := filepath.Join(t.TempDir(), "it's a dir")
	bin := fakeBin(t, dir, "baton", "#!/bin/sh\necho \"$@\" > '"+argsFile+"'\nexit 4\n")
	withExecutable(t, bin)
	root := newRepo(t)
	if err := InstallHook(root); err != nil {
		t.Fatal(err)
	}
	code, stderr := runHook(t, root, "/usr/bin:/bin") // baton not on PATH
	if code != 4 {
		t.Fatalf("exit = %d (stderr %q)", code, stderr)
	}
	if got := strings.TrimSpace(readFile(t, argsFile)); got != "check --staged --hook" {
		t.Fatalf("baton args = %q", got)
	}
	// Binary gone: fall back to PATH.
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	pathDir := t.TempDir()
	fakeBin(t, pathDir, "baton", "#!/bin/sh\nexit 5\n")
	if code, stderr := runHook(t, root, pathDir+":/usr/bin:/bin"); code != 5 {
		t.Fatalf("PATH fallback exit = %d (stderr %q)", code, stderr)
	}
}

func TestExecutableOnlyUsedWhenNamedBaton(t *testing.T) {
	withExecutable(t, "/somewhere/gate.test")
	if got := batonPath(); got != "" {
		t.Fatalf("batonPath = %q", got)
	}
	withExecutable(t, "/opt/x/baton")
	if got := batonPath(); got != "/opt/x/baton" {
		t.Fatalf("batonPath = %q", got)
	}
}

func TestHookRunsGitleaksWithoutBaton(t *testing.T) {
	root := newRepo(t)
	if err := InstallHook(root); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args")
	fakeBin(t, bin, "gitleaks", "#!/bin/sh\n[ \"$1 $2\" = 'git --help' ] && exit 0\necho \"$@\" > '"+argsFile+"'\nexit 1\n")
	code, stderr := runHook(t, root, bin+":/usr/bin:/bin")
	if code != 1 || !strings.Contains(stderr, "baton not found") {
		t.Fatalf("exit = %d stderr %q", code, stderr)
	}
	if got := strings.TrimSpace(readFile(t, argsFile)); got != "git --pre-commit --staged --redact --no-banner ." {
		t.Fatalf("gitleaks args = %q", got)
	}
	// Neither baton nor gitleaks: allow the commit, loudly.
	code, stderr = runHook(t, root, "/usr/bin:/bin")
	if code != 0 || !strings.Contains(stderr, "NOT checked") {
		t.Fatalf("exit = %d stderr %q", code, stderr)
	}
}

func TestChainedHookKeepsName(t *testing.T) {
	root := newRepo(t)
	dir := hooksDir(t, root)
	marker := filepath.Join(t.TempDir(), "ran")
	// Husky-style dispatch on the hook name.
	husky := "#!/bin/sh\n[ \"$(basename \"$0\")\" = pre-commit ] || exit 0\necho ran > '" + marker + "'\nexit 0\n"
	fakeBin(t, dir, "pre-commit", husky)
	if err := InstallHook(root); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dir, "baton-chained", "pre-commit")); got != husky {
		t.Fatalf("chained = %q", got)
	}
	if code, stderr := runHook(t, root, "/usr/bin:/bin"); code != 0 {
		t.Fatalf("exit = %d stderr %q", code, stderr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("chained hook did not see its own name")
	}
	if err := UninstallHook(root); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dir, "pre-commit")); got != husky {
		t.Fatalf("restored = %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "baton-chained")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("baton-chained dir left: %v", err)
	}
}

func TestLegacyChainedHookMigrated(t *testing.T) {
	legacy := "#!/bin/sh\n# baton-managed pre-commit hook.\nexec true\n"
	t.Run("install moves it", func(t *testing.T) {
		root := newRepo(t)
		dir := hooksDir(t, root)
		fakeBin(t, dir, "pre-commit", legacy)
		fakeBin(t, dir, legacyChainedName, gitleaksHook)
		if err := InstallHook(root); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, filepath.Join(dir, ChainedHookName)); got != gitleaksHook {
			t.Fatalf("chained = %q", got)
		}
		if _, err := os.Stat(filepath.Join(dir, legacyChainedName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("legacy chained hook left")
		}
	})
	t.Run("uninstall restores it", func(t *testing.T) {
		root := newRepo(t)
		dir := hooksDir(t, root)
		fakeBin(t, dir, "pre-commit", legacy)
		fakeBin(t, dir, legacyChainedName, gitleaksHook)
		if err := UninstallHook(root); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, filepath.Join(dir, "pre-commit")); got != gitleaksHook {
			t.Fatalf("restored = %q", got)
		}
	})
}

func TestHookWorksWithoutBatonOnPath(t *testing.T) {
	tests := []struct {
		name    string
		chained string // "" = none
		baton   bool   // fake baton on PATH
		exit    int
		stderr  string
	}{
		{"chained ok, no baton", "#!/bin/sh\nexit 0\n", false, 0, "baton not found"},
		{"chained fails, no baton", "#!/bin/sh\nexit 1\n", false, 1, ""},
		{"no chained, no baton", "", false, 0, "baton not found"},
		{"chained ok, baton runs", "#!/bin/sh\nexit 0\n", true, 3, ""},
		{"chained fails, baton not run", "#!/bin/sh\nexit 2\n", true, 2, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := newRepo(t)
			dir := hooksDir(t, root)
			if tt.chained != "" {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "pre-commit"), []byte(tt.chained), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := InstallHook(root); err != nil {
				t.Fatal(err)
			}
			path := "/usr/bin:/bin"
			argsFile := filepath.Join(t.TempDir(), "args")
			if tt.baton {
				bin := t.TempDir()
				fake := "#!/bin/sh\necho \"$@\" > " + argsFile + "\nexit 3\n"
				if err := os.WriteFile(filepath.Join(bin, "baton"), []byte(fake), 0o755); err != nil {
					t.Fatal(err)
				}
				path = bin + ":" + path
			}
			cmd := exec.Command(filepath.Join(dir, "pre-commit"))
			cmd.Dir = root
			cmd.Env = []string{"PATH=" + path, "HOME=" + t.TempDir()}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			err := cmd.Run()
			code := 0
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if code != tt.exit {
				t.Fatalf("exit = %d, want %d (stderr %q)", code, tt.exit, stderr.String())
			}
			if !strings.Contains(stderr.String(), tt.stderr) {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tt.stderr)
			}
			if tt.baton && tt.exit == 3 {
				if got := strings.TrimSpace(readFile(t, argsFile)); got != "check --staged --hook" {
					t.Fatalf("baton args = %q", got)
				}
			}
		})
	}
}

func TestHookCommitIntegration(t *testing.T) {
	root := newRepo(t)
	dir := hooksDir(t, root)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pre-commit"), []byte("#!/bin/sh\necho chained-ran >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := InstallHook(root); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "a.txt", "x\n")
	runGit(t, root, "add", "a.txt")
	cmd := exec.Command("git", "-C", root, "commit", "-q", "-m", "x")
	cmd.Env = append(os.Environ(), "PATH=/usr/bin:/bin")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "chained-ran") {
		t.Fatalf("commit should be blocked by chained hook: %v\n%s", err, out)
	}
}

func TestKitHookMatchesEmbedded(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "kit", "hooks", "pre-commit"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != HookScript {
		t.Fatal("kit/hooks/pre-commit differs from gate.HookScript")
	}
}

func TestChainedRelativeSymlinkStillResolves(t *testing.T) {
	root := newRepo(t)
	dir := hooksDir(t, root)
	marker := filepath.Join(t.TempDir(), "ran")
	fakeBin(t, filepath.Join(root, ".husky"), "pre-commit", "#!/bin/sh\necho ran > '"+marker+"'\n")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../.husky/pre-commit", filepath.Join(dir, "pre-commit")); err != nil {
		t.Fatal(err)
	}
	if err := InstallHook(root); err != nil {
		t.Fatal(err)
	}
	if code, stderr := runHook(t, root, "/usr/bin:/bin"); code != 0 {
		t.Fatalf("exit = %d stderr %q", code, stderr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("chained symlinked hook did not run")
	}
	if err := UninstallHook(root); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(filepath.Join(dir, "pre-commit")); err != nil || got != "../../.husky/pre-commit" {
		t.Fatalf("restored link = %q %v", got, err)
	}
}
