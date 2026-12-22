package main

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"baton/internal/config"
	"baton/internal/settings"
	"baton/internal/state"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func writeUserConfig(t *testing.T, body string) {
	t.Helper()
	if err := os.MkdirAll(config.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.DefaultPath(), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func paused(e *env) bool { return settings.Bool(e.db, settings.KeyDispatchPaused, false) }

func TestFirstStartOfANewInstallPausesTheDispatcher(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	e, err := openEnv()
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	if paused(e) {
		t.Fatal("opening the database paused it; only the first serve does")
	}
	if err := firstStart(e, quietLog()); err != nil {
		t.Fatal(err)
	}
	if !paused(e) || settings.Get(e.db, settings.KeyDispatchPauseNote, "") != newInstallPauseNote {
		t.Fatal("a new install must start paused, with its reason")
	}
	// The owner resumes; a later start must not pause again.
	if err := settings.SetDispatchPaused(e.db, false); err != nil {
		t.Fatal(err)
	}
	if err := firstStart(e, quietLog()); err != nil || paused(e) {
		t.Fatalf("second start paused again (%v)", err)
	}
}

func TestFirstStartKeepsAnExistingInstallAsItWas(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// An existing install: a database an earlier Baton made, so it has no new-install row.
	db, err := state.Open(filepath.Join(home, ".local", "share", "baton", "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM settings WHERE key = ?`, state.KeyFreshInstall); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	e, err := openEnv()
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	if err := firstStart(e, quietLog()); err != nil {
		t.Fatal(err)
	}
	if paused(e) {
		t.Fatal("an existing database without a dispatcher row became paused")
	}
}

func TestFirstStartHonoursWhatTheOwnerSet(t *testing.T) {
	for name, tc := range map[string]struct{ cfg string }{
		"enabled true":  {"[dispatch]\nenabled = true\n"},
		"enabled false": {"[dispatch]\nenabled = false\n"},
		"server role":   {"role = \"server\"\n"},
		"satellite":     {"role = \"satellite\"\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			writeUserConfig(t, tc.cfg)
			e, err := openEnv()
			if err != nil {
				t.Fatal(err)
			}
			defer e.close()
			if err := firstStart(e, quietLog()); err != nil {
				t.Fatal(err)
			}
			if paused(e) {
				t.Fatal("paused although the owner or the role decided")
			}
			if settings.Get(e.db, state.KeyFreshInstall, "") != "" {
				t.Error("the new-install row was not consumed")
			}
		})
	}
	t.Run("another dispatch key is not enabled", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		writeUserConfig(t, "[dispatch]\ndaily_usd = 5\n")
		e, err := openEnv()
		if err != nil {
			t.Fatal(err)
		}
		defer e.close()
		if err := firstStart(e, quietLog()); err != nil || !paused(e) {
			t.Fatalf("paused = %v, %v", paused(e), err)
		}
	})
}

func TestVaultAbsentButOptional(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	present := t.TempDir()
	for name, tc := range map[string]struct {
		cfg  config.Config
		want bool
	}{
		"local, no vault_path, folder missing": {config.Config{VaultPath: missing}, true},
		"local, no vault_path, folder there":   {config.Config{VaultPath: present}, false},
		"vault_path named, folder missing":     {config.Config{VaultPath: missing, VaultPathSet: true}, false},
		"server role, folder missing":          {config.Config{VaultPath: missing, Role: config.RoleServer}, false},
	} {
		if got := vaultAbsentButOptional(tc.cfg); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
