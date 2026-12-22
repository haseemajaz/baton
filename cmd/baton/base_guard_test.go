package main

import (
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/projects"
	"baton/internal/state"
)

// The server's BaseGuard holds a server-homed project to its recorded base branch and fails closed when the
// home cannot be read.
func TestServerBaseGuard(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO project_home (project_id, home, forgejo_repo, base_branch) VALUES ('adopted', 'server', 'labs/labs', 'dev')`,
		`INSERT INTO project_home (project_id, home, forgejo_repo) VALUES ('made', 'server', 'baton/x')`,
		`INSERT INTO project_home (project_id, home) VALUES ('mine', 'local')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	guard := serverBaseGuard(db)
	for _, c := range []struct{ id, head, want string }{
		{"adopted", "dev", ""},
		{"adopted", "master", `base branch is "dev"`},
		{"adopted", "main", `base branch is "dev"`},
		{"made", "main", ""},
		{"made", "dev", `base branch is "main"`},
		{"mine", "anything", ""},
		{"unknown", "main", ""}, // no row: not homed on the server
	} {
		err := guard(projects.Project{ID: c.id, Name: c.id}, c.head)
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("guard(%s on %s) = %v, want %q", c.id, c.head, err, c.want)
		}
	}
	_ = db.Close() // the home can no longer be read: fail closed
	if err := guard(projects.Project{ID: "adopted", Name: "adopted"}, "dev"); err == nil || !strings.Contains(err.Error(), "cannot read the project's home") {
		t.Fatalf("guard with an unreadable db = %v, want a refusal", err)
	}
}
