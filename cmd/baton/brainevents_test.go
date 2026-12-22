package main

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"baton/internal/backlog"
	"baton/internal/projects"
	"baton/internal/retro"
	"baton/internal/state"
)

func brainRows(t *testing.T, db *state.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT tool, origin, op, target, project_id FROM brain_events ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var tool, origin, op, target, project string
		if err := rows.Scan(&tool, &origin, &op, &target, &project); err != nil {
			t.Fatal(err)
		}
		out = append(out, tool+"|"+origin+"|"+op+"|"+target+"|"+project)
	}
	return out
}

func TestBatonBrainWritesAreRecorded(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ok := func(projects.Project, backlog.Item, string) error { return nil }
	bad := func(projects.Project, backlog.Item, string) error { return errors.New("locked") }
	noted := projects.Project{ID: "p1", BrainNote: "02_Projects/A/A.md"}
	if err := recordDecisionWrite(db, ok)(noted, backlog.Item{ID: "D-1"}, "yes"); err != nil {
		t.Fatal(err)
	}
	if err := recordDecisionWrite(db, ok)(projects.Project{ID: "p2"}, backlog.Item{ID: "D-2"}, "yes"); err != nil {
		t.Fatal(err) // no linked note: the hook skips, nothing is recorded
	}
	if err := recordDecisionWrite(db, bad)(noted, backlog.Item{ID: "D-3"}, "yes"); err == nil {
		t.Fatal("hook error swallowed")
	}

	recordRetroWrites(db, "/vault", retro.Report{Path: "/r.md", Lessons: []string{"x"}})
	recordRetroWrites(db, "/vault", retro.Report{Path: "/r.md"})                                                                // log only
	recordRetroWrites(db, "/vault", retro.Report{Path: "/r.md", Lessons: []string{"x"}, BrainErr: errors.New("conflict copy")}) // nothing claimed
	recordRetroWrites(db, "/vault", retro.Report{Lessons: []string{"x"}})                                                       // dry run
	recordRetroWrites(db, "", retro.Report{Path: "/r.md", Lessons: []string{"x"}})                                              // no vault

	want := []string{
		"baton|baton|write|02_Projects/A/A.md|p1",
		"baton|baton|write|" + retro.LessonsNote + "|",
		"baton|baton|log||",
		"baton|baton|log||",
	}
	if got := brainRows(t, db); !slices.Equal(got, want) {
		t.Fatalf("brain events = %q, want %q", got, want)
	}
}
