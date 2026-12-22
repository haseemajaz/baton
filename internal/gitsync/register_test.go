package gitsync

import (
	"path/filepath"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/state"
)

// Registering a clone never turns a stored work project into a private one (a repo of the same folder
// that the roots now call private); a project that is new takes the profile given.
func TestRegisterCloneKeepsAWorkProfile(t *testing.T) {
	for _, name := range []string{"yonder", "acme"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := state.Open(filepath.Join(dir, "state.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			cfg := config.Default()
			cfg.WorkProfileName = name
			cfg.Server.ReposDir = filepath.Join(dir, "repos")
			r := &Repos{Syncer: &Syncer{DB: db, Cfg: cfg, Now: func() time.Time { return day }}}
			path := filepath.Join(dir, "repos", "shop")
			p := projects.Project{ID: projects.ID(path), Path: path, Name: "shop", Profile: name, Git: true, Track: projects.TrackTracked}
			if _, err := projects.Sync(db, []projects.Project{p}); err != nil {
				t.Fatal(err)
			}
			again := p
			again.Profile = "private"
			if err := r.registerClone(again, "owner", "shop", "ssh://forgejo.test/owner/shop.git", "main"); err != nil {
				t.Fatal(err)
			}
			if got, err := projects.Get(db, "shop"); err != nil || got.Profile != name {
				t.Fatalf("profile = %q (%v), want %q kept", got.Profile, err, name)
			}
			fresh := projects.Project{Path: filepath.Join(dir, "repos", "own"), Name: "own", Profile: "private", Git: true}
			fresh.ID = projects.ID(fresh.Path)
			if err := r.registerClone(fresh, "owner", "own", "ssh://forgejo.test/owner/own.git", "main"); err != nil {
				t.Fatal(err)
			}
			if got, _ := projects.Get(db, "own"); got.Profile != "private" {
				t.Fatalf("a new project's profile = %q", got.Profile)
			}
		})
	}
}
