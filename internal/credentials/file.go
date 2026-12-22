package credentials

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// fileStore keeps one file per credential in a directory, mode 0600.
type fileStore struct{ dir string }

// File returns a Store backed by files in dir (created 0700 when missing).
// Writes are atomic (temp file in the same directory, fsync, rename). Reads
// refuse a file that is group or world accessible, and anything that is not a
// regular file.
func File(dir string) Store { return &fileStore{dir: dir} }

func (s *fileStore) path(name string) (string, error) {
	if err := ValidName(name); err != nil {
		return "", err
	}
	return filepath.Join(s.dir, name), nil
}

// Get returns the value without one trailing newline, or ErrNotFound. An
// empty file is a removed credential (see tombstone).
func (s *fileStore) Get(name string) (string, error) {
	p, err := s.path(name)
	if err != nil {
		return "", err
	}
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("credential %s: %w", name, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("credential %s: not a regular file", name)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("credential %s: mode %04o is group or world accessible, want 0600", name, fi.Mode().Perm())
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", fmt.Errorf("credential %s: %w", name, err)
	}
	v := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if v == "" {
		return "", errRemoved
	}
	return v, nil
}

// Set writes the value atomically with mode 0600. It refuses a directory or
// an existing credential that is a symlink or any other non-regular file:
// systemd reads LoadCredential= files as root, so a planted link must never
// be written through, nor silently replaced (the owner removes it by hand).
func (s *fileStore) Set(name, value string) error {
	p, err := s.path(name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("credential %s: %w", name, err)
	}
	if fi, err := os.Lstat(s.dir); err != nil {
		return fmt.Errorf("credential %s: %w", name, err)
	} else if !fi.IsDir() {
		return fmt.Errorf("credential %s: %s is not a directory (a symlink?); refusing to write", name, s.dir)
	}
	if fi, err := os.Lstat(p); err == nil && !fi.Mode().IsRegular() {
		return fmt.Errorf("credential %s: %s is not a regular file (a symlink?); remove it by hand, then set it again", name, p)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("credential %s: %w", name, err)
	}
	tmp, err := os.CreateTemp(s.dir, ".tmp-"+name+"-")
	if err != nil {
		return fmt.Errorf("credential %s: %w", name, err)
	}
	tn := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(tn)
		return fmt.Errorf("credential %s: %w", name, err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		return fail(err)
	}
	if _, err := tmp.WriteString(value); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tn)
		return fmt.Errorf("credential %s: %w", name, err)
	}
	if err := os.Rename(tn, p); err != nil {
		_ = os.Remove(tn)
		return fmt.Errorf("credential %s: %w", name, err)
	}
	return nil
}

// Has reports whether the credential is set and readable.
func (s *fileStore) Has(name string) bool { _, err := s.Get(name); return err == nil }

func (s *fileStore) describe(name string) string {
	return "file " + filepath.Join(s.dir, name) + " (mode 0600)"
}
