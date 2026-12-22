package satellite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/projects"
)

func TestPreviewNamesNestedRepos(t *testing.T) {
	cases := []struct {
		name    string
		profile string
		repos   []string // children with a .git directory
		files   []string // children with a .git file
		plain   []string // children without git
		link    string   // child that is a symlink to a repository elsewhere
		want    []string
		not     []string
	}{
		{name: "no repository", profile: "private", plain: []string{"docs"}, want: []string{"not a git repository"}, not: []string{"holds"}},
		{name: "one", profile: "private", repos: []string{"shop_app"}, plain: []string{"docs"},
			want: []string{`holds a git repository in its folder "shop_app"`, "move it out", "baton scan", "Adopt from Forgejo", "baton home adopt"}, not: []string{"docs"}},
		{name: "git file", profile: "private", files: []string{"wt"}, want: []string{`"wt"`}},
		{name: "several are capped at three", profile: "private", repos: []string{"d", "b", "a", "c"},
			want: []string{`git repositories in its folders "a", "b", "c" and more`}, not: []string{`"d"`}},
		{name: "symlink is not followed", profile: "private", link: "linked", want: []string{"not a git repository"}, not: []string{"linked"}},
		{name: "hidden and node_modules are skipped", profile: "private", repos: []string{".cache", "node_modules"}, want: []string{"not a git repository"}, not: []string{"holds"}},
		{name: "a work project names nothing", profile: "work", repos: []string{"shop_app"}, want: []string{"not a git repository"}, not: []string{"shop_app"}},
		{name: "a restricted name is not named", profile: "private", repos: []string{"work-tools"}, want: []string{"not a git repository"}, not: []string{"work-tools", "holds"}},
	}
	mk := func(t *testing.T, path string) {
		t.Helper()
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, n := range c.repos {
				mk(t, filepath.Join(dir, n, ".git"))
			}
			for _, n := range c.plain {
				mk(t, filepath.Join(dir, n))
			}
			for _, n := range c.files {
				mk(t, filepath.Join(dir, n))
				if err := os.WriteFile(filepath.Join(dir, n, ".git"), []byte("gitdir: /x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if c.link != "" {
				other := t.TempDir()
				mk(t, filepath.Join(other, ".git"))
				if err := os.Symlink(other, filepath.Join(dir, c.link)); err != nil {
					t.Fatal(err)
				}
			}
			cfg := testCfg
			cfg.WorkProfileName = "work"
			m := &Mover{Cfg: cfg, DB: newDB(t)}
			p := projects.Project{ID: projects.ID(dir), Path: dir, Name: "leads", Profile: c.profile}
			pv, err := m.Preview(context.Background(), p)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(pv.Refusals, "; ")
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("refusals %q, want %q", got, w)
				}
			}
			for _, n := range c.not {
				if strings.Contains(got, n) {
					t.Errorf("refusals %q must not contain %q", got, n)
				}
			}
		})
	}
}
