package main

import (
	"archive/tar"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/credentials"

	_ "modernc.org/sqlite" // registers the "sqlite" driver used for VACUUM INTO
)

func init() {
	register("backup", "encrypted nightly backup of state, credentials, config and the Syncthing identity [--to DIR] [--keep 14] [--prune-weeks N] [--no-push]", cmdBackup)
}

// recipientCredential is the credential holding the age public key the backups
// are encrypted to.
const recipientCredential = "backup-age-recipient"

// drillRecipientCredential is an optional second age public key. Its private half lives
// on the VM (credential backup-drill-identity), so the weekly restore drill can decrypt the
// newest backup unattended; the main key stays off the VM. Not set: backups have one recipient
// and the drill only checks what it can without a key (see deploy/restore-drill.sh).
const drillRecipientCredential = "backup-drill-recipient"

// backupOpts configures one backup run.
type backupOpts struct {
	DB       string // SQLite state file to snapshot
	CredsDir string // credentials directory, archived as credentials/<name>
	To       string // clone of the backup repo; receives baton-<time>.age
	Keep     int    // backups kept in To (the working tree)
	// PruneWeeks is how many weekly branches (backups-<ISO year>-W<week>) stay in the remote
	// and the local clone; older ones are deleted after a push. 0 deletes nothing (the
	// default: the VM only appends until the owner decides otherwise), 1 is refused by config.
	PruneWeeks int
	// ConfigPath is the server's config.toml, archived as config/config.toml (no secrets in
	// it: those live in CredsDir); empty skips it, a configured but missing file is an error.
	ConfigPath string
	// SyncthingDir is Syncthing's home; its identity (cert.pem, key.pem) and config.xml are
	// archived as syncthing/<name>. A missing directory or file is skipped: not every host runs it.
	SyncthingDir string
	Push         bool              // push the commit to origin
	NoGit        bool              // skip commit and push (rotation still runs)
	Store        credentials.Store // supplies recipientCredential
	Now          func() time.Time
}

var (
	backupFileRe = regexp.MustCompile(`^baton-\d{8}-\d{6}\.age$`)
	// An age recipient is one token (age1..., ssh-ed25519 ... with a comment is refused on purpose).
	recipientRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+/=_-]{7,}$`)
)

// weekBranchPrefix starts the name of a weekly backup branch.
const weekBranchPrefix = "backups-"

var weekBranchRe = regexp.MustCompile(`^backups-\d{4}-W\d{2}$`)

// weekBranch names the branch that holds the backups of now's ISO week (UTC, like the file names).
func weekBranch(now time.Time) string {
	y, w := now.UTC().ISOWeek()
	return fmt.Sprintf("%s%04d-W%02d", weekBranchPrefix, y, w)
}

// fileWeekBranch is the weekly branch a backup file belongs to ("" for a name that is not one).
func fileWeekBranch(name string) string {
	if !backupFileRe.MatchString(name) {
		return ""
	}
	t, err := time.Parse("20060102-150405", strings.TrimSuffix(strings.TrimPrefix(name, "baton-"), ".age"))
	if err != nil {
		return ""
	}
	return weekBranch(t)
}

// runBackup writes an age-encrypted archive (state.sqlite, credentials/*, config/config.toml
// and syncthing/*) into o.To, rotates old ones, then commits to the week's branch and
// pushes it. The only plaintext on disk is the VACUUM INTO snapshot, in a 0700 temp dir
// removed on every path. It returns the new file name. A failed push still returns the
// name, with an error.
//
// Repo growth: the remote's main is protected (no force-push), so history cannot be
// squashed there. Backups are committed to one orphan branch per ISO week instead
// (backups-2026-W51): never rewritten, never forced, a week's branch holds at most seven
// archives. Nothing is ever deleted unless PruneWeeks is set: then, after each push, the
// branches beyond the newest PruneWeeks are deleted (a plain branch delete, which the
// protection of main does not touch) and the server's repository GC drops their objects.
// main itself is never written.
func runBackup(ctx context.Context, o backupOpts) (string, error) {
	if o.Keep < 1 {
		return "", errors.New("--keep must be at least 1")
	}
	if st, err := os.Stat(o.To); err != nil || !st.IsDir() {
		return "", fmt.Errorf("backup dir %s is not a directory", o.To)
	}
	if _, err := os.Stat(o.DB); err != nil {
		return "", fmt.Errorf("state db: %w", err)
	}
	if st, err := os.Stat(o.CredsDir); err != nil || !st.IsDir() {
		return "", fmt.Errorf("credentials dir %s is not readable (a backup without credentials is useless)", o.CredsDir)
	}
	rec, err := o.Store.Get(recipientCredential)
	if err != nil {
		return "", fmt.Errorf("age recipient: credential %s: %w", recipientCredential, err)
	}
	rec = strings.TrimSpace(rec)
	if !recipientRe.MatchString(rec) {
		return "", fmt.Errorf("credential %s is not a single age public key", recipientCredential)
	}
	recipients := []string{rec}
	switch d, err := o.Store.Get(drillRecipientCredential); {
	case errors.Is(err, credentials.ErrNotFound):
	case err != nil:
		return "", fmt.Errorf("age recipient: credential %s: %w", drillRecipientCredential, err)
	default:
		d = strings.TrimSpace(d)
		if !recipientRe.MatchString(d) {
			return "", fmt.Errorf("credential %s is not a single age public key", drillRecipientCredential)
		}
		if d != rec {
			recipients = append(recipients, d)
		}
	}
	agePath, err := exec.LookPath("age")
	if err != nil {
		return "", errors.New("age binary not found on PATH")
	}

	tmp, err := os.MkdirTemp("", "baton-backup-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := os.Chmod(tmp, 0o700); err != nil {
		return "", err
	}
	snap := filepath.Join(tmp, "state.sqlite")
	if err := vacuumInto(ctx, o.DB, snap); err != nil {
		return "", fmt.Errorf("sqlite snapshot: %w", err)
	}

	now := o.Now()
	name := "baton-" + now.UTC().Format("20060102-150405") + ".age"
	final := filepath.Join(o.To, name)
	partial := filepath.Join(o.To, "."+name+".partial")
	defer func() { _ = os.Remove(partial) }()

	if err := encryptArchive(ctx, agePath, recipients, partial, snap, o, now); err != nil {
		return "", err
	}
	if err := os.Rename(partial, final); err != nil {
		return "", err
	}
	removed, err := rotateBackups(o.To, o.Keep)
	if err != nil {
		return name, err
	}
	if o.NoGit {
		return name, nil
	}
	if err := ignorePartials(o.To); err != nil {
		return name, err
	}
	return name, commitWeekly(ctx, o, now, name, removed)
}

// commitWeekly commits the week's backups to the week's orphan branch, pushes it and
// prunes the branches beyond PruneWeeks (when set). Only this week's archives and .gitignore are
// staged: a leftover .partial, a stray file or an archive of an earlier week (kept
// in the working tree for a quick local restore, and in its own branch) never lands in
// this commit.
func commitWeekly(ctx context.Context, o backupOpts, now time.Time, name string, removed []string) error {
	branch := weekBranch(now)
	if cur, _ := backupGit(ctx, o.To, "symbolic-ref", "--short", "-q", "HEAD"); cur != branch {
		if gitRun(ctx, o.To, "show-ref", "--verify", "--quiet", "refs/heads/"+branch) == nil {
			if err := gitRun(ctx, o.To, "checkout", "-q", branch); err != nil {
				return fmt.Errorf("git checkout %s: %w", branch, err)
			}
		} else if o.Push && remoteHasBranch(ctx, o.To, branch) {
			// A clone made in the middle of the week (a rebuilt VM, a restored clone): this week's
			// branch exists on the remote, so build on it; a fresh orphan would be refused as
			// non-fast-forward by the push, which is never forced.
			if err := gitRun(ctx, o.To, "fetch", "-q", "origin", "refs/heads/"+branch+":refs/remotes/origin/"+branch); err != nil {
				return fmt.Errorf("git fetch %s: %w", branch, err)
			}
			// symbolic-ref + a mixed reset instead of a checkout: the working tree (.gitignore, archives
			// of this week) stays as it is, a checkout would refuse to overwrite those untracked files.
			if err := gitRun(ctx, o.To, "symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
				return fmt.Errorf("git symbolic-ref %s: %w", branch, err)
			}
			if err := gitRun(ctx, o.To, "reset", "-q", "origin/"+branch); err != nil {
				return fmt.Errorf("git reset to origin/%s: %w", branch, err)
			}
		} else {
			// A fresh week: a branch without history, so nothing of the earlier weeks is carried along.
			if err := gitRun(ctx, o.To, "checkout", "-q", "--orphan", branch); err != nil {
				return fmt.Errorf("git checkout --orphan %s: %w", branch, err)
			}
			if err := gitRun(ctx, o.To, "rm", "-r", "-q", "--cached", "--ignore-unmatch", "--", "."); err != nil {
				return fmt.Errorf("git rm --cached: %w", err)
			}
		}
	}
	files, err := weekFiles(o.To, branch)
	if err != nil {
		return err
	}
	if len(removed) > 0 { // rotated out of the working tree: gone from the branch too
		if err := gitRun(ctx, o.To, append([]string{"rm", "-q", "--cached", "--ignore-unmatch", "--"}, removed...)...); err != nil {
			return fmt.Errorf("git rm: %w", err)
		}
	}
	if err := gitRun(ctx, o.To, append([]string{"add", "-A", "--", ".gitignore"}, files...)...); err != nil {
		return fmt.Errorf("git add: %w", err)
	}
	if err := gitRun(ctx, o.To, "-c", "user.name=baton", "-c", "user.email=baton@localhost", "commit", "-q", "-m", "backup "+name); err != nil {
		return fmt.Errorf("git commit: %w", err)
	}
	if o.Push {
		if err := gitRun(ctx, o.To, "push", "origin", "HEAD"); err != nil {
			return fmt.Errorf("git push (the encrypted backup is committed locally): %w", err)
		}
	}
	if err := pruneWeeks(ctx, o, branch); err != nil {
		return fmt.Errorf("pruning old backup weeks (today's backup is pushed): %w", err)
	}
	return nil
}

// remoteHasBranch reports whether origin has the branch (an unreachable origin counts as no:
// the push then fails with the real reason).
func remoteHasBranch(ctx context.Context, dir, branch string) bool {
	out, err := backupGit(ctx, dir, "ls-remote", "--heads", "origin", "refs/heads/"+branch)
	return err == nil && out != ""
}

// weekFiles lists the archives in dir that belong to branch's week.
func weekFiles(dir, branch string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if e.Type().IsRegular() && fileWeekBranch(e.Name()) == branch {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// pruneWeeks deletes the weekly branches older than the newest PruneWeeks (current
// included), locally and, when pushing, on origin; then drops the local objects they held.
// Branch names sort by time. Nothing else is touched: main and any other branch stay.
func pruneWeeks(ctx context.Context, o backupOpts, current string) error {
	keep := o.PruneWeeks
	if keep <= 0 {
		return nil // opt-in: by default the VM never deletes a backup
	}
	stale := func(names []string) []string {
		set := map[string]bool{current: true}
		for _, n := range names {
			if weekBranchRe.MatchString(n) {
				set[n] = true
			}
		}
		all := make([]string, 0, len(set))
		for n := range set {
			all = append(all, n)
		}
		sort.Strings(all)
		if len(all) <= keep {
			return nil
		}
		return all[:len(all)-keep]
	}
	var errs []error
	local, err := backupGit(ctx, o.To, "for-each-ref", "--format=%(refname:short)", "refs/heads/"+weekBranchPrefix+"*")
	if err != nil {
		return err
	}
	drop := stale(strings.Fields(local))
	for _, n := range drop {
		if n == current {
			continue
		}
		if err := gitRun(ctx, o.To, "branch", "-D", "-q", n); err != nil {
			errs = append(errs, err)
		}
	}
	if o.Push {
		heads, err := backupGit(ctx, o.To, "ls-remote", "--heads", "origin", "refs/heads/"+weekBranchPrefix+"*")
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		var remote []string
		for _, l := range strings.Split(heads, "\n") {
			if f := strings.Fields(l); len(f) == 2 {
				remote = append(remote, strings.TrimPrefix(f[1], "refs/heads/"))
			}
		}
		for _, n := range stale(remote) {
			if n == current {
				continue
			}
			if err := gitRun(ctx, o.To, "push", "origin", "--delete", n); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if len(drop) > 0 { // best effort: the objects of the deleted branches
		_ = gitRun(ctx, o.To, "reflog", "expire", "--expire=now", "--all")
		_ = gitRun(ctx, o.To, "gc", "-q", "--prune=now")
	}
	return errors.Join(errs...)
}

// vacuumInto takes a consistent online snapshot of src into dst (a new file).
func vacuumInto(ctx context.Context, src, dst string) error {
	db, err := sql.Open("sqlite", "file:"+src+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", dst); err != nil {
		return err
	}
	return os.Chmod(dst, 0o600)
}

// encryptArchive streams a tar of the snapshot and credentials into `age -r`.
// The tar never touches the disk; only the ciphertext lands in out.
func encryptArchive(ctx context.Context, agePath string, recipients []string, out, snap string, o backupOpts, now time.Time) error {
	args := []string{}
	for _, r := range recipients {
		args = append(args, "-r", r)
	}
	cmd := exec.CommandContext(ctx, agePath, append(args, "-o", out)...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start age: %w", err)
	}
	werr := writeArchive(stdin, snap, o, now)
	cerr := stdin.Close()
	if werr != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	switch {
	case werr != nil:
		return fmt.Errorf("archive: %w", werr)
	case waitErr != nil:
		return fmt.Errorf("age: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	return cerr
}

func writeArchive(w io.Writer, snap string, o backupOpts, now time.Time) error {
	tw := tar.NewWriter(w)
	add := func(name, path string) error {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(b)), ModTime: now}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	}
	if err := add("state.sqlite", snap); err != nil {
		return err
	}
	ents, err := os.ReadDir(o.CredsDir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if !e.Type().IsRegular() {
			continue // symlinks and directories are not credentials
		}
		if err := add("credentials/"+e.Name(), filepath.Join(o.CredsDir, e.Name())); err != nil {
			return err
		}
	}
	if o.ConfigPath != "" {
		if err := add("config/config.toml", o.ConfigPath); err != nil {
			return fmt.Errorf("config: %w", err)
		}
	}
	// The Syncthing device identity: without cert.pem and key.pem a rebuilt VM is a new device
	// that every peer must be told about again. Regular files only; the index DB is not needed.
	if o.SyncthingDir != "" {
		for _, n := range syncthingFiles {
			p := filepath.Join(o.SyncthingDir, n)
			if st, err := os.Lstat(p); err != nil || !st.Mode().IsRegular() {
				continue
			}
			if err := add("syncthing/"+n, p); err != nil {
				return err
			}
		}
	}
	return tw.Close()
}

// syncthingFiles is what of Syncthing's home goes into the archive.
var syncthingFiles = []string{"cert.pem", "key.pem", "config.xml", "https-cert.pem", "https-key.pem"}

// rotateBackups deletes the oldest baton-*.age files beyond keep and returns their names.
func rotateBackups(dir string, keep int) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range ents {
		if e.Type().IsRegular() && backupFileRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	var removed []string
	for len(names) > keep {
		if err := os.Remove(filepath.Join(dir, names[0])); err != nil {
			return removed, err
		}
		removed = append(removed, names[0])
		names = names[1:]
	}
	return removed, nil
}

// ignorePartials adds "*.partial" to dir/.gitignore unless a line already says so.
func ignorePartials(dir string) error {
	const line = "*.partial"
	p := filepath.Join(dir, ".gitignore")
	b, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read .gitignore: %w", err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) == line {
			return nil
		}
	}
	add := line + "\n"
	if len(b) > 0 && !strings.HasSuffix(string(b), "\n") {
		add = "\n" + add
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return fmt.Errorf("update .gitignore: %w", err)
	}
	if _, err := f.WriteString(add); err != nil {
		_ = f.Close()
		return fmt.Errorf("update .gitignore: %w", err)
	}
	return f.Close()
}

// backupConfigPath says which config.toml goes into the archive. In the server role the file is
// part of what a rebuilt VM needs, so one that is missing (a wrong --config, a moved home) fails
// the backup instead of quietly archiving less. Elsewhere (no file: the defaults were in use)
// there is nothing to archive and the path is "".
func backupConfigPath(role, path string) (string, error) {
	if _, err := os.Stat(path); err != nil {
		if role == config.RoleServer {
			return "", fmt.Errorf("the server's config.toml %s cannot be read: it is part of the backup, pass --config: %w", path, err)
		}
		return "", nil
	}
	return path, nil
}

// backupGit runs git and returns its trimmed stdout.
func backupGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

func gitRun(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// backupCreds reads credentials as the service does (credentials.Default in
// the server role): $CREDENTIALS_DIRECTORY first, then dir.
func backupCreds(cfg config.Config, dir string) credentials.Store {
	cfg.Role = config.RoleServer
	cfg.Server.CredentialsDir = dir
	return credentials.Default(cfg)
}

func cmdBackup(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	to := fs.String("to", "", "clone of the backup repo (required)")
	keep := fs.Int("keep", 14, "archives kept in the working tree")
	pruneWeeks := fs.Int("prune-weeks", -1, "weekly backup branches kept; older ones are deleted (default: [backup] prune_weeks, 0 = never delete)")
	syncthing := fs.String("syncthing", "", "Syncthing home (default ~/.config/syncthing); its identity is archived")
	cfgFile := fs.String("config", "", "config.toml to archive (default: the active one)")
	noPush := fs.Bool("no-push", false, "commit but do not push")
	noGit := fs.Bool("no-git", false, "write and rotate only, no git")
	dbPath := fs.String("db", "", "state db (default from config)")
	creds := fs.String("credentials", "", "credentials dir (default from config)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *to == "" {
		fmt.Fprintln(os.Stderr, "baton backup: --to <backup repo clone> is required")
		return 2
	}
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		return fail(err)
	}
	if *dbPath == "" {
		*dbPath = cfg.StatePath()
	}
	if *creds == "" {
		*creds = cfg.Server.CredentialsDir
	}
	if *pruneWeeks < 0 {
		*pruneWeeks = cfg.Backup.PruneWeeks
	}
	if *pruneWeeks == 1 {
		return fail(errors.New("--prune-weeks must be 0 (never delete) or at least 2"))
	}
	if *cfgFile == "" {
		*cfgFile = config.DefaultPath()
	}
	if *syncthing == "" {
		if h, err := os.UserHomeDir(); err == nil {
			*syncthing = filepath.Join(h, ".config", "syncthing")
		}
	}
	if p, err := backupConfigPath(cfg.Role, *cfgFile); err != nil {
		return fail(err)
	} else {
		*cfgFile = p
	}
	name, err := runBackup(context.Background(), backupOpts{
		DB: *dbPath, CredsDir: *creds, To: *to, Keep: *keep, PruneWeeks: *pruneWeeks, Push: !*noPush, NoGit: *noGit,
		ConfigPath: *cfgFile, SyncthingDir: *syncthing,
		Store: backupCreds(cfg, *creds),
		Now:   time.Now,
	})
	if name != "" {
		fmt.Fprintln(out, name)
	}
	if err != nil {
		return fail(err)
	}
	return 0
}
