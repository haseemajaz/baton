package main

import (
	"archive/tar"
	"bytes"
	"database/sql"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"baton/internal/credentials"
	"baton/internal/state"
)

const fakeAge = `#!/bin/sh
echo "age $*" >>"$FAKE_LOG"
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-o" ]; then out="$2"; shift; fi
  shift
done
if [ -n "${FAKE_AGE_FAIL:-}" ]; then
  echo partial >"$out"
  cat >/dev/null
  exit 1
fi
cat >"$out"
`

const fakeGit = `#!/bin/sh
echo "git $*" >>"$FAKE_LOG"
case " $* " in
  *" push "*) [ -z "${FAKE_GIT_PUSH_FAIL:-}" ] || exit 1 ;;
esac
exit 0
`

// backupEnv is a temp world: fake age and git on PATH, a state DB with a
// marker row, a credentials dir, an empty backup dir and a TMPDIR to inspect.
type backupEnv struct {
	db, creds, to, tmp, log string
	store                   *credentials.Memory
}

func newBackupEnv(t *testing.T) backupEnv {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	for name, body := range map[string]string{"age": fakeAge, "git": fakeGit} {
		p := filepath.Join(bin, name)
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e := backupEnv{
		db: filepath.Join(root, "data", "state.sqlite"), creds: filepath.Join(root, "creds"),
		to: filepath.Join(root, "backups"), tmp: filepath.Join(root, "tmp"), log: filepath.Join(root, "fake.log"),
		store: credentials.NewMemory(),
	}
	for _, d := range []string{e.creds, e.to, e.tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	db, err := state.Open(e.db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO events(kind, project_id, text, ts) VALUES('test','p','marker-row',1)`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.creds, "telegram-token"), []byte("s3cret-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.store.Set("backup-age-recipient", "age1testrecipient"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("TMPDIR", e.tmp)
	t.Setenv("FAKE_LOG", e.log)
	return e
}

func (e backupEnv) opts(n int) backupOpts {
	return backupOpts{
		DB: e.db, CredsDir: e.creds, To: e.to, Keep: 14, Push: true, Store: e.store,
		Now: func() time.Time { return time.Date(2026, 12, 18, 3, 0, n, 0, time.UTC) },
	}
}

func readLog(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var n []string
	for _, x := range ents {
		n = append(n, x.Name())
	}
	sort.Strings(n)
	return n
}

func TestBackupEncryptsAndRotates(t *testing.T) {
	e := newBackupEnv(t)
	if err := os.WriteFile(filepath.Join(e.to, "README.md"), []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 15; i++ {
		if _, err := runBackup(t.Context(), e.opts(i)); err != nil {
			t.Fatalf("backup %d: %v", i, err)
		}
	}
	names := dirNames(t, e.to)
	var age []string
	for _, n := range names {
		switch {
		case n == "README.md", n == ".gitignore":
		case strings.HasPrefix(n, "baton-") && strings.HasSuffix(n, ".age"):
			age = append(age, n)
		default:
			t.Errorf("unexpected file %q left in the backup dir (plaintext or partial?)", n)
		}
	}
	if len(age) != 14 {
		t.Fatalf("kept %d backups, want 14: %v", len(age), age)
	}
	if age[0] != "baton-20261218-030001.age" || age[13] != "baton-20261218-030014.age" {
		t.Errorf("oldest was not the one rotated out: first %s last %s", age[0], age[13])
	}
	if left := dirNames(t, e.tmp); len(left) != 0 {
		t.Errorf("temp dir not cleaned: %v", left)
	}
	lg := readLog(t, e.log)
	for _, want := range []string{"git -C " + e.to + " add", "commit", "push origin HEAD"} {
		if strings.Count(lg, want) != 15 {
			t.Errorf("git log has %d x %q, want 15:\n%s", strings.Count(lg, want), want, lg)
		}
	}
	if strings.Contains(lg, "force") || strings.Contains(lg, " -f") {
		t.Errorf("backup must never force-push: %s", lg)
	}
}

func TestBackupArchiveHoldsDBAndCredentials(t *testing.T) {
	e := newBackupEnv(t)
	name, err := runBackup(t.Context(), e.opts(0))
	if err != nil {
		t.Fatal(err)
	}
	if name != "baton-20261218-030000.age" {
		t.Errorf("name %q", name)
	}
	raw, err := os.ReadFile(filepath.Join(e.to, name))
	if err != nil {
		t.Fatal(err)
	}
	// The fake age stores its stdin, so the stream is the plaintext tar.
	got := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Mode&0o077 != 0 {
			t.Errorf("%s mode %o is group/world accessible", h.Name, h.Mode)
		}
		b, _ := io.ReadAll(tr)
		got[h.Name] = b
	}
	if string(got["credentials/telegram-token"]) != "s3cret-token" {
		t.Errorf("credential missing from archive: %v", got)
	}
	snap := filepath.Join(t.TempDir(), "restored.sqlite")
	if err := os.WriteFile(snap, got["state.sqlite"], 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+snap)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM events WHERE text = 'marker-row'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("snapshot lacks the marker row (n=%d err=%v)", n, err)
	}
	// age gets the public recipient only; no secret and no plaintext path reaches argv.
	lg := readLog(t, e.log)
	if !strings.Contains(lg, "age -r age1testrecipient -o ") {
		t.Errorf("age argv: %s", lg)
	}
	if strings.Contains(lg, "s3cret-token") || strings.Contains(lg, "state.sqlite") {
		t.Errorf("argv leaks secrets or plaintext paths: %s", lg)
	}
}

func TestBackupAgeFailureLeavesNothing(t *testing.T) {
	e := newBackupEnv(t)
	t.Setenv("FAKE_AGE_FAIL", "1")
	if _, err := runBackup(t.Context(), e.opts(0)); err == nil {
		t.Fatal("want an error when age fails")
	}
	if n := dirNames(t, e.to); len(n) != 0 {
		t.Errorf("backup dir not empty after failure: %v", n)
	}
	if n := dirNames(t, e.tmp); len(n) != 0 {
		t.Errorf("plaintext left in TMPDIR after failure: %v", n)
	}
	if strings.Contains(readLog(t, e.log), "git ") {
		t.Error("git ran although encryption failed")
	}
}

func TestBackupNeedsRecipient(t *testing.T) {
	e := newBackupEnv(t)
	o := e.opts(0)
	o.Store = credentials.NewMemory()
	_, err := runBackup(t.Context(), o)
	if err == nil || !strings.Contains(err.Error(), "backup-age-recipient") {
		t.Fatalf("want an error naming backup-age-recipient, got %v", err)
	}
	if n := dirNames(t, e.to); len(n) != 0 {
		t.Errorf("wrote files without a recipient: %v", n)
	}
	for _, bad := range []string{"-o /etc/passwd", "age1x\nage1y", ""} {
		_ = o.Store.Set("backup-age-recipient", bad)
		if _, err := runBackup(t.Context(), o); err == nil {
			t.Errorf("recipient %q accepted", bad)
		}
	}
}

func TestBackupPushFailureKeepsLocalCopy(t *testing.T) {
	e := newBackupEnv(t)
	t.Setenv("FAKE_GIT_PUSH_FAIL", "1")
	name, err := runBackup(t.Context(), e.opts(0))
	if err == nil || !strings.Contains(err.Error(), "push") {
		t.Fatalf("want a push error, got %v", err)
	}
	if _, serr := os.Stat(filepath.Join(e.to, name)); serr != nil {
		t.Errorf("encrypted backup should stay after a failed push: %v", serr)
	}
	if n := dirNames(t, e.tmp); len(n) != 0 {
		t.Errorf("TMPDIR not clean: %v", n)
	}
}

func TestBackupNoPushNoGit(t *testing.T) {
	e := newBackupEnv(t)
	o := e.opts(0)
	o.Push = false
	if _, err := runBackup(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	lg := readLog(t, e.log)
	if !strings.Contains(lg, "commit") || strings.Contains(lg, "push") {
		t.Errorf("--no-push should commit but not push: %s", lg)
	}
	o.NoGit = true
	o.Now = func() time.Time { return time.Date(2026, 12, 19, 3, 0, 0, 0, time.UTC) }
	if err := os.Remove(e.log); err != nil {
		t.Fatal(err)
	}
	if _, err := runBackup(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readLog(t, e.log), "git ") {
		t.Error("--no-git ran git")
	}
}

func TestBackupMissingCredentialsDirFails(t *testing.T) {
	e := newBackupEnv(t)
	o := e.opts(0)
	o.CredsDir = filepath.Join(t.TempDir(), "nope")
	if _, err := runBackup(t.Context(), o); err == nil {
		t.Fatal("a backup without credentials must fail, not silently skip them")
	}
	if n := dirNames(t, e.to); len(n) != 0 {
		t.Errorf("files written: %v", n)
	}
}

func TestBackupCommandFlags(t *testing.T) {
	e := newBackupEnv(t)
	t.Setenv("HOME", t.TempDir())
	// The recipient comes from $CREDENTIALS_DIRECTORY like every other credential.
	cd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cd, "backup-age-recipient"), []byte("age1fromfile\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", cd)
	var out bytes.Buffer
	code := cmdBackup([]string{"--to", e.to, "--db", e.db, "--credentials", e.creds, "--no-push"}, &out)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	if !strings.Contains(out.String(), "baton-") || !strings.Contains(readLog(t, e.log), "age -r age1fromfile ") {
		t.Errorf("out %q log %q", out.String(), readLog(t, e.log))
	}
	if code := cmdBackup(nil, &out); code != 2 {
		t.Errorf("missing --to should exit 2, got %d", code)
	}
}

// TestBackupCommitsOnlyBackupFiles runs real git: a leftover .partial from an
// interrupted run and any other stray file stay out of the commit, rotated-out
// backups are committed as deletions, and *.partial is added to .gitignore once.
func TestBackupCommitsOnlyBackupFiles(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	e := newBackupEnv(t)
	shim := "#!/bin/sh\nexec " + realGit + ` "$@"` + "\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(e.log), "bin", "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(realGit, append([]string{"-C", e.to}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	git("init", "-q")
	for name, body := range map[string]string{
		".baton-20261218-020000.age.partial": "half-written ciphertext",
		"stray.txt":                          "not a backup",
		".gitignore":                         "*.tmp",
	} {
		if err := os.WriteFile(filepath.Join(e.to, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		o := e.opts(i)
		o.Keep, o.Push = 2, false
		if _, err := runBackup(t.Context(), o); err != nil {
			t.Fatalf("backup %d: %v", i, err)
		}
	}
	tracked := strings.Fields(git("ls-files"))
	want := []string{".gitignore", "baton-20261218-030001.age", "baton-20261218-030002.age"}
	if strings.Join(tracked, " ") != strings.Join(want, " ") {
		t.Errorf("tracked %v, want %v", tracked, want)
	}
	gi, err := os.ReadFile(filepath.Join(e.to, ".gitignore"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gi) != "*.tmp\n*.partial\n" {
		t.Errorf(".gitignore = %q, want the old line kept and *.partial added once", gi)
	}
	if st := git("status", "--porcelain"); st != "?? stray.txt\n" {
		t.Errorf("git status after the backups = %q, want only the stray file untracked", st)
	}
}

// The archive also holds config.toml and the Syncthing identity, under their own names; a
// missing Syncthing file is skipped, a configured but missing config.toml is an error.
func TestBackupArchiveHoldsConfigAndSyncthingIdentity(t *testing.T) {
	e := newBackupEnv(t)
	cfg := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfg, []byte("role = \"server\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := t.TempDir()
	for n, b := range map[string]string{"cert.pem": "CERT", "key.pem": "KEY", "config.xml": "<configuration/>", "index-v2": "not archived"} {
		if err := os.WriteFile(filepath.Join(st, n), []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(st, "https-key.pem")); err != nil {
		t.Fatal(err)
	}
	o := e.opts(0)
	o.ConfigPath, o.SyncthingDir = cfg, st
	name, err := runBackup(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(e.to, name))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(raw))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		got[h.Name] = string(b)
	}
	for n, want := range map[string]string{"config/config.toml": "role = \"server\"\n", "syncthing/cert.pem": "CERT",
		"syncthing/key.pem": "KEY", "syncthing/config.xml": "<configuration/>"} {
		if got[n] != want {
			t.Errorf("%s = %q, want %q", n, got[n], want)
		}
	}
	for n := range got {
		if strings.Contains(n, "index") || strings.Contains(n, "https-key") {
			t.Errorf("%s must not be archived (an index DB, or a link)", n)
		}
	}
	// The key goes only through age's stdin: not in argv, not left on disk.
	if lg := readLog(t, e.log); strings.Contains(lg, "KEY") || strings.Contains(lg, "key.pem") {
		t.Errorf("argv leaks the identity: %s", lg)
	}
	if left := dirNames(t, e.tmp); len(left) != 0 {
		t.Errorf("plaintext left in TMPDIR: %v", left)
	}
	o.ConfigPath = filepath.Join(t.TempDir(), "gone.toml")
	o.Now = func() time.Time { return time.Date(2026, 12, 18, 3, 1, 0, 0, time.UTC) }
	if _, err := runBackup(t.Context(), o); err == nil {
		t.Error("a configured config.toml that is missing must fail the backup")
	}
}

func TestWeekBranch(t *testing.T) {
	tests := []struct {
		at, want string
	}{
		{"2026-12-18T03:00:00Z", "backups-2026-W51"},
		{"2026-12-20T23:59:59Z", "backups-2026-W51"}, // Sunday still W51
		{"2026-12-21T00:00:00Z", "backups-2026-W52"},
		{"2027-01-01T03:00:00Z", "backups-2026-W53"}, // ISO year, not calendar year
		{"2027-01-04T03:00:00Z", "backups-2027-W01"},
	}
	for _, tc := range tests {
		at, _ := time.Parse(time.RFC3339, tc.at)
		if got := weekBranch(at); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.at, got, tc.want)
		}
	}
	if got := fileWeekBranch("baton-20261221-030000.age"); got != "backups-2026-W52" {
		t.Errorf("file week %q", got)
	}
	if got := fileWeekBranch("README.md"); got != "" {
		t.Errorf("README is in no week: %q", got)
	}
}

// The remote keeps one orphan branch per week and only the newest PruneWeeks of them; main is
// never written, nothing is forced, an old week stays restorable while it exists, and the
// local clone drops the same branches.
func TestBackupWeeklyBranchesAreOrphansAndOldOnesDeleted(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	e := newBackupEnv(t)
	shim := "#!/bin/sh\nexec " + realGit + ` "$@"` + "\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(e.log), "bin", "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	run := func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command(realGit, append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	remote := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command(realGit, "init", "-q", "--bare", "-b", "main", remote).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	run(remote, "config", "receive.denyNonFastForwards", "true") // like a protected main: no force
	run(e.to, "init", "-q", "-b", "main")
	run(e.to, "remote", "add", "origin", remote)
	if err := os.WriteFile(filepath.Join(e.to, "README.md"), []byte("backups"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(e.to, "add", "README.md")
	run(e.to, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "init")
	run(e.to, "push", "-q", "origin", "main")
	mainSHA := run(remote, "rev-parse", "refs/heads/main")

	start := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC) // a Monday: W50
	var names []string
	for w := range 7 { // seven weeks, two backups in the first of them
		for d := range 2 {
			if w > 0 && d > 0 {
				continue
			}
			at := start.AddDate(0, 0, 7*w+d)
			o := e.opts(0)
			o.Keep, o.PruneWeeks = 20, 3
			o.Now = func() time.Time { return at }
			n, err := runBackup(t.Context(), o)
			if err != nil {
				t.Fatalf("week %d: %v", w, err)
			}
			names = append(names, n)
		}
	}
	heads := strings.Fields(run(remote, "for-each-ref", "--format=%(refname:short)", "refs/heads/"))
	want := []string{"backups-2027-W01", "backups-2027-W02", "backups-2027-W03", "main"}
	if strings.Join(heads, " ") != strings.Join(want, " ") {
		t.Fatalf("remote branches %v, want %v", heads, want)
	}
	if got := run(remote, "rev-parse", "refs/heads/main"); got != mainSHA {
		t.Errorf("main moved from %s to %s: backups must not touch it", mainSHA, got)
	}
	for _, b := range want[:3] {
		if n := strings.Fields(run(remote, "rev-list", "--max-parents=0", b)); len(n) != 1 {
			t.Errorf("%s has %d root commits", b, len(n))
		}
		if p := run(remote, "rev-list", "--count", b); p != "1" {
			t.Errorf("%s has %s commits: each week starts a fresh history with one backup", b, p)
		}
		if files := strings.Fields(run(remote, "ls-tree", "-r", "--name-only", b)); len(files) != 2 || files[0] != ".gitignore" {
			t.Errorf("%s holds %v, want .gitignore and that week's archive only", b, files)
		}
	}
	// The local clone follows: same branches, and the archive of a week that is gone is
	// not restorable from git any more, the newest are.
	local := strings.Fields(run(e.to, "for-each-ref", "--format=%(refname:short)", "refs/heads/"))
	if strings.Join(local, " ") != strings.Join(want, " ") {
		t.Errorf("local branches %v, want %v", local, want)
	}
	if out := run(remote, "ls-tree", "-r", "--name-only", "backups-2027-W03"); !strings.Contains(out, names[len(names)-1]) {
		t.Errorf("the newest archive %s is not in its week branch: %s", names[len(names)-1], out)
	}
	// Restoring from an old week that still exists: its file is readable from the branch.
	if out := run(remote, "ls-tree", "-r", "--name-only", "backups-2027-W02"); !strings.Contains(out, names[len(names)-2]) {
		t.Errorf("week W02 archive missing: %s", out)
	}
}

// A failed delete of an old week is reported (the repo would otherwise grow unnoticed) but
// today's backup is pushed.
func TestBackupReportsFailedWeekPrune(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	e := newBackupEnv(t)
	shim := "#!/bin/sh\nexec " + realGit + ` "$@"` + "\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(e.log), "bin", "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	remote := filepath.Join(t.TempDir(), "remote.git")
	for _, args := range [][]string{{"init", "-q", "--bare", remote}, {"-C", remote, "config", "receive.denyDeletes", "true"},
		{"-C", e.to, "init", "-q"}, {"-C", e.to, "remote", "add", "origin", remote}} {
		if out, err := exec.Command(realGit, args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	var last error
	for w := range 3 {
		at := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC).AddDate(0, 0, 7*w)
		o := e.opts(0)
		o.PruneWeeks = 2
		o.Now = func() time.Time { return at }
		_, last = runBackup(t.Context(), o)
	}
	if last == nil || !strings.Contains(last.Error(), "pruning old backup weeks") {
		t.Fatalf("want the failed prune reported, got %v", last)
	}
	out, err := exec.Command(realGit, "-C", remote, "for-each-ref", "--format=%(refname:short)", "refs/heads/").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "backups-2026-W52") {
		t.Errorf("today's backup must be on the remote: %s %v", out, err)
	}
}

// An optional second recipient (the drill key) is added to age's arguments; a bad one is refused.
func TestBackupDrillRecipient(t *testing.T) {
	e := newBackupEnv(t)
	o := e.opts(0)
	if err := e.store.Set("backup-drill-recipient", "age1drillrecipient"); err != nil {
		t.Fatal(err)
	}
	if _, err := runBackup(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	if lg := readLog(t, e.log); !strings.Contains(lg, "age -r age1testrecipient -r age1drillrecipient -o ") {
		t.Errorf("age argv: %s", lg)
	}
	_ = e.store.Set("backup-drill-recipient", "-o /etc/passwd")
	o.Now = func() time.Time { return time.Date(2026, 12, 18, 3, 5, 0, 0, time.UTC) }
	if _, err := runBackup(t.Context(), o); err == nil {
		t.Error("a bad drill recipient was accepted")
	}
}

// realBackupWorld is newBackupEnv with real git, a bare remote with main (protected: no
// non-fast-forward) and a clone of it as the backup dir.
func realBackupWorld(t *testing.T) (e backupEnv, remote string, run func(dir string, args ...string) string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	e = newBackupEnv(t)
	shim := "#!/bin/sh\nexec " + realGit + ` "$@"` + "\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(e.log), "bin", "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	run = func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command(realGit, append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	remote = filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command(realGit, "init", "-q", "--bare", "-b", "main", remote).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	run(remote, "config", "receive.denyNonFastForwards", "true")
	run(e.to, "init", "-q", "-b", "main")
	run(e.to, "remote", "add", "origin", remote)
	if err := os.WriteFile(filepath.Join(e.to, "README.md"), []byte("backups"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(e.to, "add", "README.md")
	run(e.to, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "-m", "init")
	run(e.to, "push", "-q", "origin", "main")
	return e, remote, run
}

// The VM only appends until the owner decides: with prune_weeks unset (0) no branch is ever deleted,
// on the remote or in the clone, but each week still gets its own orphan branch.
func TestBackupNeverDeletesByDefault(t *testing.T) {
	e, remote, run := realBackupWorld(t)
	start := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)
	for w := range 7 {
		at := start.AddDate(0, 0, 7*w)
		o := e.opts(0)
		o.Keep = 20
		o.Now = func() time.Time { return at }
		if o.PruneWeeks != 0 {
			t.Fatal("the zero value must mean never delete")
		}
		if _, err := runBackup(t.Context(), o); err != nil {
			t.Fatalf("week %d: %v", w, err)
		}
	}
	for name, dir := range map[string]string{"remote": remote, "clone": e.to} {
		heads := strings.Fields(run(dir, "for-each-ref", "--format=%(refname:short)", "refs/heads/"))
		if len(heads) != 8 { // seven weeks and main
			t.Errorf("%s branches %v: want the seven weeks and main, nothing deleted", name, heads)
		}
	}
	for _, b := range strings.Fields(run(remote, "for-each-ref", "--format=%(refname:short)", "refs/heads/backups-*")) {
		if n := run(remote, "rev-list", "--count", b); n != "1" {
			t.Errorf("%s has %s commits, want one orphan commit per week here", b, n)
		}
	}
	if lg := readLog(t, e.log); strings.Contains(lg, "--delete") {
		t.Errorf("a delete ran: %s", lg)
	}
}

// A clone made in the middle of a week (a rebuilt VM) builds on the remote's branch of that week:
// the next backup is a fast-forward and the earlier archive of the week stays in the history.
func TestBackupFreshCloneMidWeekBuildsOnTheRemoteBranch(t *testing.T) {
	e, remote, run := realBackupWorld(t)
	monday := time.Date(2026, 12, 14, 3, 0, 0, 0, time.UTC)
	o := e.opts(0)
	o.Now = func() time.Time { return monday }
	first, err := runBackup(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	// A second machine: a fresh clone, empty working tree.
	e2 := e
	e2.to = filepath.Join(t.TempDir(), "clone2")
	run(filepath.Dir(e2.to), "clone", "-q", remote, e2.to)
	o2 := e2.opts(0)
	o2.Now = func() time.Time { return monday.AddDate(0, 0, 2) }
	second, err := runBackup(t.Context(), o2)
	if err != nil {
		t.Fatalf("the backup from a fresh mid-week clone: %v", err)
	}
	files := strings.Fields(run(remote, "ls-tree", "-r", "--name-only", "backups-2026-W51"))
	if !slices.Contains(files, first) || !slices.Contains(files, second) {
		t.Errorf("week branch holds %v, want both %s and %s", files, first, second)
	}
	if n := run(remote, "rev-list", "--count", "backups-2026-W51"); n != "2" {
		t.Errorf("%s commits, want 2 (a fast-forward, not a new history)", n)
	}
}

// A server whose config.toml cannot be read must not produce a backup without it; any other
// role with no file was running on defaults and archives nothing.
func TestBackupConfigPath(t *testing.T) {
	present := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(present, []byte("role = \"server\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "nope.toml")
	if p, err := backupConfigPath("server", present); err != nil || p != present {
		t.Errorf("present: %q %v", p, err)
	}
	if _, err := backupConfigPath("server", missing); err == nil || !strings.Contains(err.Error(), "--config") {
		t.Errorf("server without config.toml: %v, want a failure naming --config", err)
	}
	if p, err := backupConfigPath("local", missing); err != nil || p != "" {
		t.Errorf("local without config.toml: %q %v, want nothing archived and no error", p, err)
	}
}
