package web

import (
	"strings"
	"testing"

	"baton/internal/agents"
	"baton/internal/restrict"
)

// The text of a waiting session goes to Telegram: no work project, unknown folder or restricted term.
func TestWaitTextNamesNoWorkProject(t *testing.T) {
	s, p := newServer(t)
	a := agents.Session{ProjectID: p.ID, Project: p.Name, Tool: "claude", LastAction: "Bash deploy"}
	for _, c := range []struct {
		name   string
		pol    restrict.Policy
		change func(*agents.Session)
		named  bool
	}{
		{"a private project", restrict.New("acme", true, nil), func(*agents.Session) {}, true},
		{"a work project", restrict.New(p.Profile, true, nil), func(*agents.Session) {}, false},
		{"a restricted term in the action", restrict.New("acme", true, []string{"acme"}), func(a *agents.Session) { a.LastAction = "Bash cd /x/ACME" }, false},
		{"no known project", restrict.New("acme", true, nil), func(a *agents.Session) { a.ProjectID, a.Project = "", "" }, false},
		{"no policy set", restrict.Policy{}, func(*agents.Session) {}, false},
	} {
		x := a
		c.change(&x)
		got := (&Live{DB: s.DB, Policy: c.pol}).waitText(x)
		if strings.Contains(got, p.Name) != c.named || strings.Contains(got, x.LastAction) != c.named {
			t.Errorf("%s: %q, want named = %v", c.name, got, c.named)
		}
	}
}
