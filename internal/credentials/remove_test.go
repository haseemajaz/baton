package credentials

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"baton/internal/config"
)

func TestRemove(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (Store, func(t *testing.T))
	}{
		{"memory", func(t *testing.T) (Store, func(t *testing.T)) {
			return NewMemory(), func(*testing.T) {}
		}},
		{"file deletes", func(t *testing.T) (Store, func(t *testing.T)) {
			dir := t.TempDir()
			return File(dir), func(t *testing.T) {
				if _, err := os.Lstat(filepath.Join(dir, "x-token")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("file still there: %v", err)
				}
			}
		}},
		{"server tombstone hides the systemd copy", func(t *testing.T) (Store, func(t *testing.T)) {
			etc, sd := t.TempDir(), t.TempDir()
			if err := File(sd).Set("x-token", "start-time-copy"); err != nil {
				t.Fatal(err)
			}
			cfg := config.Default()
			cfg.Role = config.RoleServer
			cfg.Server.CredentialsDir = etc
			return defaultWith(cfg, NewMemory(), sd), func(t *testing.T) {
				fi, err := os.Stat(filepath.Join(etc, "x-token"))
				if err != nil {
					t.Fatalf("tombstone missing (LoadCredential needs the file): %v", err)
				}
				if fi.Size() != 0 || fi.Mode().Perm() != 0o600 {
					t.Errorf("tombstone size %d mode %v", fi.Size(), fi.Mode().Perm())
				}
			}
		}},
		{"mac keychain and file fallback", func(t *testing.T) (Store, func(t *testing.T)) {
			t.Setenv("HOME", t.TempDir())
			kc := NewMemory()
			cfg := config.Default()
			s := defaultWith(cfg, kc, "")
			if err := File(filepath.Join(config.Dir(), "credentials")).Set("x-token", "plaintext-fallback"); err != nil {
				t.Fatal(err)
			}
			return s, func(t *testing.T) {
				if kc.Has("x-token") {
					t.Error("keychain item left")
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, check := tc.setup(t)
			if err := s.Set("x-token", "v1"); err != nil {
				t.Fatal(err)
			}
			where, err := Remove(s, "x-token")
			if err != nil || where == "" {
				t.Fatalf("Remove = %q, %v", where, err)
			}
			if _, err := s.Get("x-token"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Get after Remove = %v, want ErrNotFound", err)
			}
			if s.Has("x-token") {
				t.Fatal("Has after Remove")
			}
			check(t)
			// Removing again is fine, and a new Set brings it back.
			if _, err := Remove(s, "x-token"); err != nil {
				t.Fatalf("second Remove: %v", err)
			}
			if err := s.Set("x-token", "v2"); err != nil {
				t.Fatal(err)
			}
			if v, _ := s.Get("x-token"); v != "v2" {
				t.Fatalf("after re-Set = %q", v)
			}
		})
	}
	if _, err := Remove(NewMemory(), "Bad Name"); err == nil {
		t.Error("invalid name accepted")
	}
}
