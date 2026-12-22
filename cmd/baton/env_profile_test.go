package main

import (
	"os"
	"path/filepath"
	"testing"

	"baton/internal/config"
	"baton/internal/settings"
)

// Opening the state renames the stored work profile when work_profile_name changed since the data was
// written, and does nothing when it did not.
func TestOpenEnvAppliesTheWorkProfileName(t *testing.T) {
	home := newHome(t)
	e, err := openEnv()
	if err != nil {
		t.Fatal(err)
	}
	// Data written by a build that always said "yonder" (no marker yet).
	if _, err := e.db.Exec(`INSERT INTO projects (id, name, path, profile) VALUES ('p-old', 'shop', '/x/shop', 'yonder')`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`DELETE FROM settings WHERE key = ?`, "work_profile_applied"); err != nil {
		t.Fatal(err)
	}
	e.close()

	// The owner keeps "yonder": nothing changes.
	writeProfileConfig(t, home, "work_profile_name = \"yonder\"\n")
	e, err = openEnv()
	if err != nil {
		t.Fatal(err)
	}
	var profile string
	if err := e.db.QueryRow(`SELECT profile FROM projects WHERE id = 'p-old'`).Scan(&profile); err != nil || profile != "yonder" {
		t.Fatalf("profile = %q, %v", profile, err)
	}
	if got := settings.Get(e.db, "work_profile_applied", ""); got != "yonder" {
		t.Fatalf("marker = %q", got)
	}
	e.close()

	// Another name is applied once.
	writeProfileConfig(t, home, "work_profile_name = \"acme\"\n")
	e, err = openEnv()
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	if err := e.db.QueryRow(`SELECT profile FROM projects WHERE id = 'p-old'`).Scan(&profile); err != nil || profile != "acme" {
		t.Fatalf("profile = %q, %v", profile, err)
	}
}

func writeProfileConfig(t *testing.T, home, extra string) {
	t.Helper()
	cfg := extra + "\n[[roots]]\npath = \"~/code/work\"\nprofile = \"work\"\n\n[[roots]]\npath = \"~/code/private\"\nprofile = \"private\"\n"
	if err := os.WriteFile(filepath.Join(home, ".config", "baton", "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(config.DefaultPath()); err != nil {
		t.Fatal(err)
	}
}
