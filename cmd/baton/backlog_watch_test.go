package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"baton/internal/projects"
	"baton/internal/state"
)

// T-50: a BACKLOG.md created while serve runs is reported like an edit of one, not only after a restart.
func TestBacklogWatcher(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	add := func(name string) projects.Project {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		p := projects.Project{ID: projects.ID(dir), Path: dir, Name: name, Profile: "private", Track: projects.TrackTracked}
		if _, err := projects.Sync(db, []projects.Project{p}); err != nil {
			t.Fatal(err)
		}
		if err := projects.SetTrack(db, p.ID, projects.TrackTracked); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write := func(p projects.Project, mod time.Time) {
		path := filepath.Join(p.Path, "BACKLOG.md")
		if err := os.WriteFile(path, []byte("# Backlog\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	old, fresh := add("old"), add("fresh")
	base := time.Now().Add(-time.Hour)
	write(old, base)

	var got []string
	w := &backlogWatcher{db: db, onChange: func(p projects.Project) { got = append(got, p.Name) }}
	steps := []struct {
		name string
		do   func()
		want []string
	}{
		{"priming reports nothing", func() {}, nil},
		{"unchanged", func() {}, nil},
		{"a new file", func() { write(fresh, base) }, []string{"fresh"}},
		{"reported once", func() {}, nil},
		{"an edit", func() { write(old, base.Add(time.Minute)) }, []string{"old"}},
	}
	for _, s := range steps {
		got = nil
		s.do()
		w.scan()
		if !slices.Equal(got, s.want) {
			t.Errorf("%s: reported %v, want %v", s.name, got, s.want)
		}
	}
}
