package gitsync

import (
	"strings"
	"testing"

	"baton/internal/projects"
)

// A paused sync is told through Telegram: a work project stays unnamed, its reason included.
func TestPausedAlertNamesNoWorkProject(t *testing.T) {
	var got string
	s := &Syncer{Alert: func(title, body string) { got = title + ": " + body }}
	s.Cfg.WorkProfileName, s.Cfg.RestrictedTerms = "acme", []string{"acme"}
	for _, c := range []struct {
		p      projects.Project
		reason string
		named  bool
	}{
		{projects.Project{Name: "alpha", Profile: "private"}, "main is gone", true},
		{projects.Project{Name: "shop", Profile: "acme"}, "main is gone", false},
		{projects.Project{Name: "Acme-tools", Profile: "private"}, "main is gone", false},
		{projects.Project{Name: "alpha", Profile: "private"}, "no branch acme/main", false},
	} {
		s.alertPaused(c.p, c.reason)
		if strings.Contains(got, c.p.Name) != c.named || strings.Contains(got, c.reason) != c.named {
			t.Errorf("%s (%s): %q, want named = %v", c.p.Name, c.p.Profile, got, c.named)
		}
	}
}
