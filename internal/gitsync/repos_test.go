package gitsync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/state"
)

// TestReposCloneRegistersServerProject: a home move's server side creates
// the Forgejo repo, clones it over its SSH URL into repos_dir and registers
// a tracked, server-homed project. The API token appears neither in the
// clone URL nor anywhere in the clone's git config.
func TestReposCloneRegistersServerProject(t *testing.T) {
	dir := t.TempDir()
	bare := filepath.Join(dir, "forgejo", "baton", "gamma.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, bare, "init", "-q", "--bare", "-b", "main")
	seed := filepath.Join(dir, "seed")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "init", "-q", "-b", "main")
	writeFile(t, seed, "README.md", "# gamma\n")
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "-q", "-m", "init")
	git(t, seed, "push", "-q", bare, "main")

	ff := &fakeForgejo{repos: map[string]bool{}, ssh: func(string) string { return bare }}
	srv := httptest.NewServer(ff.handler(t))
	defer srv.Close()
	db, err := state.Open(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.Server.ReposDir = filepath.Join(dir, "repos")
	cfg.Server.ForgejoURL, cfg.Server.ForgejoOwner = srv.URL, "baton"
	r := &Repos{
		Forgejo: func() (Forgejo, error) {
			return Forgejo{URL: srv.URL, Owner: "baton", Token: "s3cret", HTTP: srv.Client()}, nil
		},
		Syncer: &Syncer{DB: db, Cfg: cfg},
	}
	url, err := r.EnsureRepo("gamma")
	if err != nil || url != bare {
		t.Fatalf("EnsureRepo = %q %v", url, err)
	}
	id, err := r.CloneProject(context.Background(), "baton", "gamma", url)
	if err != nil {
		t.Fatal(err)
	}
	p, err := projects.Get(db, id)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(cfg.Server.ReposDir, "gamma"); p.Path != want || p.Name != "gamma" || p.Track != projects.TrackTracked || !p.Git || p.Profile != "private" {
		t.Fatalf("project = %+v, want tracked private git project at %s", p, want)
	}
	var home, repo string
	var hold int
	if err := db.QueryRow(`SELECT home, forgejo_repo, dispatch_hold FROM project_home WHERE project_id = ?`, id).Scan(&home, &repo, &hold); err != nil || home != "server" || repo != "baton/gamma" {
		t.Fatalf("project_home = %q %q %v", home, repo, err)
	}
	if hold != 1 {
		t.Fatal("a freshly cloned project is not held: its Ready @agent items would run without the owner's browser action")
	}
	if got := git(t, p.Path, "remote", "get-url", Remote); got != bare || strings.Contains(got, "s3cret") {
		t.Fatalf("remote = %q", got)
	}
	cfgFile, err := os.ReadFile(filepath.Join(p.Path, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cfgFile), "s3cret") {
		t.Fatalf(".git/config holds the token:\n%s", cfgFile)
	}
	// Moving the same repo again finds the clone and keeps the project.
	if again, err := r.CloneProject(context.Background(), "baton", "gamma", url); err != nil || again != id {
		t.Fatalf("second clone = %q %v", again, err)
	}
	// Without a Forgejo token nothing is created.
	r.Forgejo = func() (Forgejo, error) { return Forgejo{}, os.ErrNotExist }
	if _, err := r.EnsureRepo("delta"); err == nil {
		t.Fatal("EnsureRepo without Forgejo credentials succeeded")
	}
}

// seedBare makes a bare repo at path with one commit on main.
func seedBare(t *testing.T, path, readme string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, path, "init", "-q", "--bare", "-b", "main")
	seed := t.TempDir()
	git(t, seed, "init", "-q", "-b", "main")
	writeFile(t, seed, "README.md", readme)
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "-q", "-m", "init")
	git(t, seed, "push", "-q", path, "main")
}

// TestCloneProjectTwoOwnersSameRepoName: baton/shared and an adopted
// home/shared get separate directories (the create owner keeps
// repos/<name>, an adopted repo goes to repos/<owner>@<name>, one path
// component), separate project rows and keys, and the second project is
// named <owner>-<name>.
func TestCloneProjectTwoOwnersSameRepoName(t *testing.T) {
	dir := t.TempDir()
	batonBare, homeBare := filepath.Join(dir, "baton-shared.git"), filepath.Join(dir, "home-shared.git")
	seedBare(t, batonBare, "# baton copy\n")
	seedBare(t, homeBare, "# home copy\n")
	db, err := state.Open(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.Server.ReposDir = filepath.Join(dir, "repos")
	cfg.Server.ForgejoAdoptOwners = []string{"home"}
	// The adopted repo's base branch is read from Forgejo's default_branch.
	ff := &fakeForgejo{repos: map[string]bool{"home/shared": true}}
	srv := httptest.NewServer(ff.handler(t))
	defer srv.Close()
	r := &Repos{Syncer: &Syncer{DB: db, Cfg: cfg},
		Forgejo: func() (Forgejo, error) {
			return Forgejo{URL: srv.URL, Owner: "baton", Token: "s3cret", HTTP: srv.Client()}, nil
		}}

	idA, err := r.CloneProject(context.Background(), "baton", "shared", batonBare)
	if err != nil {
		t.Fatal(err)
	}
	idB, err := r.CloneProject(context.Background(), "home", "shared", homeBare)
	if err != nil {
		t.Fatal(err)
	}
	if idA == idB {
		t.Fatal("two repos of the same name share a project")
	}
	pa, _ := projects.Get(db, idA)
	pb, _ := projects.Get(db, idB)
	if pa.Path != filepath.Join(cfg.Server.ReposDir, "shared") || pb.Path != filepath.Join(cfg.Server.ReposDir, "home@shared") {
		t.Errorf("paths %q and %q", pa.Path, pb.Path)
	}
	if pa.Name != "shared" || pb.Name != "home-shared" {
		t.Errorf("names %q and %q", pa.Name, pb.Name)
	}
	if got := git(t, pa.Path, "remote", "get-url", Remote); got != batonBare {
		t.Errorf("baton clone remote %q", got)
	}
	if got := git(t, pb.Path, "remote", "get-url", Remote); got != homeBare {
		t.Errorf("adopted clone remote %q", got)
	}
	if b, _ := os.ReadFile(filepath.Join(pb.Path, "README.md")); string(b) != "# home copy\n" {
		t.Errorf("adopted clone holds %q", b)
	}
	for id, want := range map[string]string{idA: "baton/shared", idB: "home/shared"} {
		var repo, url string
		if err := db.QueryRow(`SELECT forgejo_repo, clone_url FROM project_home WHERE project_id = ?`, id).Scan(&repo, &url); err != nil || repo != want || url == "" {
			t.Errorf("project_home of %s = %q %q %v, want %s", id, repo, url, err, want)
		}
	}
	// A create-owner repo whose name equals an adopt owner's dir name cannot collide with it.
	if d := r.Syncer.RepoDirFor("home", "x"); filepath.Base(d) != "home@x" || strings.Contains(filepath.Base(d), "/") {
		t.Errorf("RepoDirFor(home, x) = %q", d)
	}
	if d := r.Syncer.RepoDirFor("Baton", "x"); d != filepath.Join(cfg.Server.ReposDir, "x") {
		t.Errorf("create owner (any case) dir %q", d)
	}
}

// After a home move Baton checks that the default branch is protected, with
// the branch object the Write-level bot may read (branch_protections needs
// admin), and turns anything else into a warning with the manual step.
func TestProtectionWarnings(t *testing.T) {
	cases := []struct {
		name      string
		ff        *fakeForgejo
		token     string
		wantNone  bool
		wantParts []string
	}{
		{name: "protected: no warning", ff: &fakeForgejo{protected: map[string]bool{"baton/gamma": true}}, wantNone: true},
		{name: "unprotected main", ff: &fakeForgejo{},
			wantParts: []string{"baton/gamma: branch main is not protected", "/baton/gamma/settings/branches", "add a rule for main", "turn off force push and deletion", "no admin rights"}},
		{name: "another default branch is the one checked", ff: &fakeForgejo{defBranch: map[string]string{"baton/gamma": "trunk"}, protected: map[string]bool{"baton/gamma": false}},
			wantParts: []string{"branch trunk is not protected", "add a rule for trunk"}},
		{name: "branch lookup fails: say it could not check", ff: &fakeForgejo{branchStatus: http.StatusInternalServerError},
			wantParts: []string{"could not check whether main is protected", "HTTP 500", "add a rule for main"}},
		{name: "bad token: say it could not check", ff: &fakeForgejo{}, token: "wrong",
			wantParts: []string{"could not check whether main is protected", "HTTP 401"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.ff.repos = map[string]bool{"baton/gamma": true}
			srv := httptest.NewServer(c.ff.handler(t))
			defer srv.Close()
			tok := "s3cret"
			if c.token != "" {
				tok = c.token
			}
			r := &Repos{Forgejo: func() (Forgejo, error) {
				return Forgejo{URL: srv.URL, Owner: "baton", Token: tok, HTTP: srv.Client()}, nil
			}}
			got := r.ProtectionWarnings(context.Background(), "baton", "gamma")
			if c.wantNone {
				if got != nil {
					t.Fatalf("warnings = %v, want none", got)
				}
			} else {
				if len(got) != 1 {
					t.Fatalf("warnings = %v, want one", got)
				}
				for _, p := range c.wantParts {
					if !strings.Contains(got[0], p) {
						t.Errorf("warning %q lacks %q", got[0], p)
					}
				}
				if strings.Contains(got[0], tok) {
					t.Errorf("warning carries the token: %q", got[0])
				}
			}
			for _, call := range c.ff.calls {
				if strings.Contains(call, "branch_protections") {
					t.Errorf("called %s: the bot cannot read it, the branch object is used instead", call)
				}
			}
		})
	}
	// No Forgejo credentials: a warning, not a failed move.
	r := &Repos{Forgejo: func() (Forgejo, error) { return Forgejo{}, os.ErrNotExist }}
	if got := r.ProtectionWarnings(context.Background(), "baton", "gamma"); len(got) != 1 || !strings.Contains(got[0], "could not check branch protection") {
		t.Fatalf("no credentials: %v", got)
	}
}
