package backlog

import (
	"bufio"
	"bytes"
	"crypto/sha1" // lock file name only, not security relevant
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"baton/internal/config"
)

// KeepDone is how many Done items stay in BACKLOG.md; older ones are archived.
const KeepDone = 30

// ErrConflict means BACKLOG.md changed on disk while an update was running.
// Nothing was written; reload and retry.
var ErrConflict = errors.New("backlog: BACKLOG.md changed on disk during update; nothing written")

// Store reads and writes a repo's BACKLOG.md and docs/backlog-archive.md.
type Store struct {
	root    string
	path    string
	archive string
	held    bool // Update runs under a lock taken by Hold
}

// OpenStore returns a store for repoRoot. It does not touch the disk.
func OpenStore(repoRoot string) *Store {
	return &Store{
		root:    repoRoot,
		path:    filepath.Join(repoRoot, "BACKLOG.md"),
		archive: filepath.Join(repoRoot, "docs", "backlog-archive.md"),
	}
}

// Path is the BACKLOG.md path.
func (s *Store) Path() string { return s.path }

// ArchivePath is the docs/backlog-archive.md path.
func (s *Store) ArchivePath() string { return s.archive }

// readState returns the file bytes and whether the file exists.
func readState(path string) ([]byte, bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return b, true, nil
}

func digest(b []byte, exists bool) string {
	if !exists {
		return "missing"
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Load parses BACKLOG.md (missing -> New()) and fills ReservedMax from the
// archive. Parse problems are available via Document.Problems.
func (s *Store) Load() (*Document, error) {
	b, exists, err := readState(s.path)
	if err != nil {
		return nil, err
	}
	return s.load(b, exists)
}

func (s *Store) load(b []byte, exists bool) (*Document, error) {
	var d *Document
	if exists {
		d, _ = Parse(b)
	} else {
		d = New()
	}
	reserved, err := s.archivedMax()
	if err != nil {
		return nil, err
	}
	for k, v := range reserved {
		d.ReservedMax[k] = max(d.ReservedMax[k], v)
	}
	return d, nil
}

// archivedMax scans item lines of the archive for the highest number per kind.
func (s *Store) archivedMax() (map[Kind]int, error) {
	out := map[Kind]int{}
	f, err := os.Open(s.archive)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		m := itemRe.FindStringSubmatch(strings.TrimRight(sc.Text(), "\r"))
		if m == nil {
			continue
		}
		if n, err := strconv.Atoi(m[3]); err == nil {
			k := Kind(m[2][0])
			out[k] = max(out[k], n)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("backlog: read archive: %w", err)
	}
	return out, nil
}

func (s *Store) lockPath() string {
	p, err := filepath.Abs(s.path)
	if err != nil {
		p = s.path
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		p = filepath.Join(dir, filepath.Base(p))
	}
	h := sha1.Sum([]byte(p))
	return filepath.Join(lockDir(), "baton-"+hex.EncodeToString(h[:])+".lock")
}

// lockDir is next to baton's state, not in TMPDIR: sandboxed processes may
// have their own TMPDIR, and macOS cleans /var/folders/*/T.
func lockDir() string {
	return filepath.Join(config.Home(), ".local", "share", "baton", "locks")
}

func (s *Store) lock() (func(), error) {
	if err := os.MkdirAll(lockDir(), 0o700); err != nil {
		return nil, fmt.Errorf("backlog: create lock dir: %w", err)
	}
	f, err := os.OpenFile(s.lockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("backlog: open lock: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("backlog: lock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// Hold takes the store's exclusive lock until release is called and returns
// a view of the store whose Update runs under that lock instead of taking it
// again. Every other writer of this BACKLOG.md (any process, any other
// Store) waits meanwhile. Use it when BACKLOG.md and other files of the repo
// must change, or be restored, together. Do not use held after release.
func (s *Store) Hold() (held *Store, release func(), err error) {
	unlock, err := s.lock()
	if err != nil {
		return nil, nil, err
	}
	h := *s
	h.held = true
	return &h, unlock, nil
}

// Update runs fn on the current document under an exclusive lock, archives
// Done items beyond KeepDone and writes the result atomically. If the file
// changed on disk after it was read, Update returns ErrConflict and leaves the
// file as it is. If fn returns an error nothing is written.
func (s *Store) Update(fn func(*Document) error) error {
	if !s.held {
		unlock, err := s.lock()
		if err != nil {
			return err
		}
		defer unlock()
	}

	orig, exists, err := readState(s.path)
	if err != nil {
		return err
	}
	sum := digest(orig, exists)
	d, err := s.load(orig, exists)
	if err != nil {
		return err
	}
	if err := fn(d); err != nil {
		return err
	}
	archived := d.ArchiveDone(KeepDone)
	out := d.Bytes()
	if exists && len(archived) == 0 && bytes.Equal(out, orig) {
		return nil
	}

	mode := fs.FileMode(0o644)
	if fi, err := os.Stat(s.path); err == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := writeTemp(s.path, out, mode)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }() // no-op after a successful rename

	if err := s.checkUnchanged(sum); err != nil {
		return err
	}
	if len(archived) > 0 {
		if err := s.appendArchive(archived); err != nil {
			return err
		}
		if err := s.checkUnchanged(sum); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("backlog: replace %s: %w", s.path, err)
	}
	return nil
}

func (s *Store) checkUnchanged(sum string) error {
	now, exists, err := readState(s.path)
	if err != nil {
		return err
	}
	if digest(now, exists) != sum {
		return ErrConflict
	}
	return nil
}

// writeTemp writes b to a temp file next to path and returns its name.
func writeTemp(path string, b []byte, mode fs.FileMode) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("backlog: temp file: %w", err)
	}
	name := f.Name()
	_, werr := f.Write(b)
	if werr == nil {
		werr = f.Sync()
	}
	if werr == nil {
		werr = f.Chmod(mode)
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(name)
		return "", fmt.Errorf("backlog: write temp file: %w", werr)
	}
	return name, nil
}

// appendArchive appends lines to docs/backlog-archive.md atomically, creating
// docs/ and the file (with a header) if needed.
func (s *Store) appendArchive(lines []string) error {
	if err := os.MkdirAll(filepath.Dir(s.archive), 0o755); err != nil {
		return fmt.Errorf("backlog: create docs dir: %w", err)
	}
	cur, exists, err := readState(s.archive)
	if err != nil {
		return err
	}
	var b bytes.Buffer
	b.Write(cur)
	if !exists || len(bytes.TrimSpace(cur)) == 0 {
		b.Reset()
		b.WriteString("# Backlog archive\n\n")
	} else if !bytes.HasSuffix(cur, []byte("\n")) {
		b.WriteByte('\n')
	}
	for _, l := range lines {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	mode := fs.FileMode(0o644)
	if fi, err := os.Stat(s.archive); err == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := writeTemp(s.archive, b.Bytes(), mode)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, s.archive); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("backlog: replace archive: %w", err)
	}
	return nil
}
