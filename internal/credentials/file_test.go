package credentials

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFileStoreModesAndAtomic(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "creds")
	s := File(dir)
	if _, err := s.Get("forgejo-token"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get unset = %v, want ErrNotFound", err)
	}
	if s.Has("forgejo-token") {
		t.Fatal("Has on unset")
	}
	if err := s.Set("forgejo-token", "s3cr3t"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, "forgejo-token"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}
	if v, err := s.Get("forgejo-token"); err != nil || v != "s3cr3t" {
		t.Fatalf("Get = %q, %v", v, err)
	}
	// Overwrite replaces the value and leaves no temp files behind.
	if err := s.Set("forgejo-token", "v2"); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Get("forgejo-token"); v != "v2" {
		t.Errorf("after overwrite = %q", v)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Errorf("dir has %d entries, want only the credential", len(ents))
	}
	// A trailing newline (from `echo x > file`) is not part of the value.
	if err := os.WriteFile(filepath.Join(dir, "nl"), []byte("abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Get("nl"); v != "abc" {
		t.Errorf("newline not trimmed: %q", v)
	}
	// Group or world readable files are refused, for every loose bit.
	for _, mode := range []os.FileMode{0o640, 0o604, 0o644, 0o660, 0o666} {
		p := filepath.Join(dir, "loose")
		_ = os.Remove(p)
		if err := os.WriteFile(p, []byte("x"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Get("loose"); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("mode %v accepted (err %v)", mode, err)
		}
		if s.Has("loose") {
			t.Errorf("Has true for mode %v", mode)
		}
	}
	// A directory or symlink is not a credential.
	if err := os.Mkdir(filepath.Join(dir, "adir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("adir"); err == nil {
		t.Error("directory accepted")
	}
	// Names are validated, so no path traversal.
	for _, bad := range []string{"", "../x", "A", "a/b"} {
		if _, err := s.Get(bad); err == nil {
			t.Errorf("Get(%q) accepted", bad)
		}
		if err := s.Set(bad, "v"); err == nil {
			t.Errorf("Set(%q) accepted", bad)
		}
	}
}

// TestFileStoreRefusesSymlinks: systemd reads LoadCredential= files as root,
// so a symlink in the credentials directory must never be written through or
// silently replaced, and a symlinked directory is refused as a whole.
func TestFileStoreRefusesSymlinks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		plant func(t *testing.T, dir, victim string) string // returns the store dir
	}{
		{"credential is a symlink", func(t *testing.T, dir, victim string) string {
			if err := os.Symlink(victim, filepath.Join(dir, "claude-token")); err != nil {
				t.Fatal(err)
			}
			return dir
		}},
		{"credential is a dangling symlink", func(t *testing.T, dir, _ string) string {
			if err := os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(dir, "claude-token")); err != nil {
				t.Fatal(err)
			}
			return dir
		}},
		{"directory is a symlink", func(t *testing.T, dir, victim string) string {
			link := filepath.Join(filepath.Dir(dir), "linked")
			if err := os.Symlink(filepath.Dir(victim), link); err != nil {
				t.Fatal(err)
			}
			return link
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "creds")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			victimDir := filepath.Join(root, "victim")
			if err := os.MkdirAll(victimDir, 0o700); err != nil {
				t.Fatal(err)
			}
			victim := filepath.Join(victimDir, "claude-token")
			if err := os.WriteFile(victim, []byte("root-only\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			s := File(tc.plant(t, dir, victim))
			if err := s.Set("claude-token", "new"); err == nil {
				t.Fatal("Set wrote through or replaced a symlink")
			}
			if b, _ := os.ReadFile(victim); string(b) != "root-only\n" {
				t.Fatalf("victim changed: %q", b)
			}
			if fi, err := os.Lstat(filepath.Join(dir, "claude-token")); err == nil && fi.Mode().IsRegular() && tc.name != "directory is a symlink" {
				t.Fatal("the symlink was replaced by a regular file")
			}
		})
	}
}
