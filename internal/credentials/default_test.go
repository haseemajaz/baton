package credentials

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/config"
)

type failing struct{}

func (failing) Get(string) (string, error) { return "", errors.New("keychain locked") }
func (failing) Set(string, string) error   { return errors.New("keychain locked") }
func (failing) Has(string) bool            { return false }

// TestDefaultServerReadsEtcThenSystemd: /etc/baton/credentials is read
// first, so `connector set` and `auth reset-totp` take effect without a
// restart; the start-time systemd copy is only the fallback.
func TestDefaultServerReadsEtcThenSystemd(t *testing.T) {
	etc, sd := t.TempDir(), t.TempDir()
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.Server.CredentialsDir = etc
	s := defaultWith(cfg, NewMemory(), sd)
	if err := File(sd).Set("forgejo-token", "from-systemd"); err != nil {
		t.Fatal(err)
	}
	if err := File(sd).Set("totp", "old-from-systemd"); err != nil {
		t.Fatal(err)
	}
	if err := File(etc).Set("totp", "reset-in-etc"); err != nil {
		t.Fatal(err)
	}
	if err := File(etc).Set("telegram-token", "from-etc"); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Get("totp"); v != "reset-in-etc" {
		t.Errorf("totp = %q, want the current file in CredentialsDir", v)
	}
	if v, _ := s.Get("forgejo-token"); v != "from-systemd" {
		t.Errorf("systemd fallback = %q", v)
	}
	if v, _ := s.Get("telegram-token"); v != "from-etc" {
		t.Errorf("etc = %q", v)
	}
	if _, err := s.Get("nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unset = %v", err)
	}
	// A value written now is read back at once, not after a restart.
	if err := s.Set("totp", "second-reset"); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Get("totp"); v != "second-reset" {
		t.Errorf("after Set totp = %q", v)
	}
	// Writes go to the configured dir, never the read-only systemd dir.
	if err := s.Set("claude-token", "v"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(etc, "claude-token")); err != nil {
		t.Error("not written to CredentialsDir")
	}
	if _, err := os.Stat(filepath.Join(sd, "claude-token")); err == nil {
		t.Error("written to systemd dir")
	}
}

func TestDefaultMacFallsBackToFile(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := config.Default()
	s := defaultWith(cfg, failing{}, "")
	if err := s.Set("claude-token", "v"); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(config.Dir(), "credentials", "claude-token")
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("fallback file: %v %v", fi, err)
	}
	if v, err := s.Get("claude-token"); err != nil || v != "v" {
		t.Errorf("Get = %q, %v", v, err)
	}
	// With a working keychain it wins and nothing lands on disk.
	mem := NewMemory()
	s2 := defaultWith(cfg, mem, "")
	_ = s2.Set("forgejo-token", "kc")
	if !mem.Has("forgejo-token") {
		t.Error("keychain not used")
	}
	if _, err := os.Stat(filepath.Join(config.Dir(), "credentials", "forgejo-token")); err == nil {
		t.Error("also written to file")
	}
}

// TestSetWhereReportsTheStore: callers can tell the user where a secret went,
// and a Keychain failure that falls back to a plaintext file is not silent.
func TestSetWhereReportsTheStore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := config.Default()
	where, err := SetWhere(defaultWith(cfg, failing{}, ""), "claude-token", "v")
	p := filepath.Join(config.Dir(), "credentials", "claude-token")
	if err != nil || !strings.Contains(where, p) || !strings.Contains(where, "plaintext") || !strings.Contains(where, "keychain locked") {
		t.Fatalf("fallback where = %q, %v", where, err)
	}
	where, err = SetWhere(defaultWith(cfg, NewMemory(), ""), "claude-token", "v")
	if err != nil || !strings.Contains(where, "Keychain") || strings.Contains(where, "plaintext") {
		t.Fatalf("keychain where = %q, %v", where, err)
	}
	etc := t.TempDir()
	cfg.Role = config.RoleServer
	cfg.Server.CredentialsDir = etc
	where, err = SetWhere(defaultWith(cfg, NewMemory(), ""), "claude-token", "v")
	if err != nil || !strings.Contains(where, filepath.Join(etc, "claude-token")) {
		t.Fatalf("server where = %q, %v", where, err)
	}
	if where, err = SetWhere(NewMemory(), "x", "v"); err != nil || where == "" {
		t.Fatalf("memory where = %q, %v", where, err)
	}
}
