package web

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"baton/internal/config"
	"baton/internal/projects"
)

// TestProjectListNotInBaton: discovered projects that are untracked or ignored are listed apart from
// the tracked ones; the server says it cannot know the Macs' and never names a work project there.
func TestProjectListNotInBaton(t *testing.T) {
	cases := []struct {
		name       string
		role       string
		want       []string // name:state:workspace
		macUnknown bool
	}{
		{name: "local", want: []string{"dormant:ignored:private", "fresh:untracked:private", "job:untracked:work"}},
		{name: "satellite", role: config.RoleSatellite, want: []string{"dormant:ignored:private", "fresh:untracked:private", "job:untracked:work"}},
		{name: "server", role: config.RoleServer, want: []string{"dormant:ignored:private", "fresh:untracked:private"}, macUnknown: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, alpha := newServer(t)
			s.Cfg.Role = c.role
			s.Cfg.WorkProfileName = "work"
			add := func(name, profile string, track int, exists bool) {
				dir := filepath.Join(t.TempDir(), name)
				if exists {
					if err := os.Mkdir(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				p := projects.Project{ID: projects.ID(dir), Path: dir, Name: name, Profile: profile, Track: track}
				if _, err := projects.Sync(s.DB, []projects.Project{p}); err != nil {
					t.Fatal(err)
				}
			}
			add("fresh", "private", projects.TrackNew, true)
			add("dormant", "private", projects.TrackIgnored, true)
			add("job", "work", projects.TrackNew, true)
			add("vanished", "private", projects.TrackNew, false)

			rec := do(t, s.Handler(), "GET", "/api/projects", "")
			if rec.Code != 200 {
				t.Fatalf("GET /api/projects: %d %s", rec.Code, rec.Body)
			}
			var v struct {
				Projects   []listedProject  `json:"projects"`
				NotInBaton []notInBatonJSON `json:"not_in_baton"`
				MacUnknown bool             `json:"mac_unknown"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range v.NotInBaton {
				got = append(got, fmt.Sprintf("%s:%s:%s", r.Name, r.State, r.Workspace))
			}
			if !slices.Equal(got, c.want) || v.MacUnknown != c.macUnknown {
				t.Errorf("not_in_baton %v mac_unknown %v, want %v %v", got, v.MacUnknown, c.want, c.macUnknown)
			}
			if len(v.Projects) != 1 || v.Projects[0].ID != alpha.ID {
				t.Errorf("projects = %+v, want only the tracked one", v.Projects)
			}
			if c.role == config.RoleServer && strings.Contains(rec.Body.String(), `"job"`) {
				t.Errorf("the server names a work project: %s", rec.Body)
			}
		})
	}
}
