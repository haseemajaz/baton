package gitsync

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/state"
)

// createFixture is a Repos over a fake Forgejo whose repos are local bare repos.
type createFixture struct {
	r       *Repos
	db      *state.DB
	cfg     config.Config
	bareDir string
	ff      *fakeForgejo
}

func newCreateFixture(t *testing.T, makeBare bool) *createFixture {
	t.Helper()
	dir := t.TempDir()
	fx := &createFixture{bareDir: filepath.Join(dir, "forgejo")}
	bare := func(key string) string {
		p := filepath.Join(fx.bareDir, strings.ReplaceAll(key, "/", "_")+".git")
		if makeBare {
			fx.makeBare(t, p)
		}
		return p
	}
	fx.ff = &fakeForgejo{repos: map[string]bool{}, ssh: bare}
	srv := httptest.NewServer(fx.ff.handler(t))
	t.Cleanup(srv.Close)
	db, err := state.Open(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	fx.db = db
	fx.cfg = config.Default()
	fx.cfg.Role = config.RoleServer
	fx.cfg.Server.ReposDir = filepath.Join(dir, "repos")
	fx.cfg.Server.ForgejoURL, fx.cfg.Server.ForgejoOwner = srv.URL, "baton"
	fx.r = &Repos{
		Forgejo: func() (Forgejo, error) {
			return Forgejo{URL: srv.URL, Owner: "baton", Token: "s3cret", HTTP: srv.Client()}, nil
		},
		Syncer: &Syncer{DB: db, Cfg: fx.cfg},
	}
	return fx
}

func (fx *createFixture) makeBare(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Stat(p); err == nil {
		return
	}
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, p, "init", "-q", "--bare", "-b", "main")
}

func files() []File {
	return []File{
		{Path: "README.md", Content: []byte("# garage-door\n")},
		{Path: "docs/notes.md", Content: []byte("notes\n")},
	}
}

func TestCreateProjectPushesFirstCommitAndRegisters(t *testing.T) {
	fx := newCreateFixture(t, true)
	out, err := fx.r.CreateProject(context.Background(), NewProject{Name: "garage-door", Files: files(), Message: "Create garage-door"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Repo != "baton/garage-door" || out.Dir != filepath.Join(fx.cfg.Server.ReposDir, "garage-door") {
		t.Fatalf("created = %+v", out)
	}
	bare := filepath.Join(fx.bareDir, "baton_garage-door.git")
	if got := git(t, bare, "log", "-1", "--format=%an <%ae>|%s", "main"); got != "Test <test@example.invalid>|Create garage-door" {
		t.Fatalf("pushed commit = %q", got)
	}
	if got := git(t, bare, "ls-tree", "-r", "--name-only", "main"); got != "README.md\ndocs/notes.md" {
		t.Fatalf("pushed files = %q", got)
	}
	p, err := projects.Get(fx.db, out.ProjectID)
	if err != nil || p.Path != out.Dir || p.Track != projects.TrackTracked || p.Profile != "private" {
		t.Fatalf("project = %+v %v", p, err)
	}
	var home, repo string
	var hold int
	if err := fx.db.QueryRow(`SELECT home, forgejo_repo, dispatch_hold FROM project_home WHERE project_id = ?`, out.ProjectID).Scan(&home, &repo, &hold); err != nil ||
		home != "server" || repo != "baton/garage-door" || hold != 1 {
		t.Fatalf("project_home = %q %q %d %v", home, repo, hold, err)
	}
	if len(out.Warnings) == 0 {
		t.Fatal("an unprotected default branch gave no warning")
	}
	cfgFile, _ := os.ReadFile(filepath.Join(out.Dir, ".git", "config"))
	if strings.Contains(string(cfgFile), "s3cret") {
		t.Fatalf(".git/config holds the token:\n%s", cfgFile)
	}
	// Creating it again is refused: the repo exists and so does the clone, and main is on Forgejo.
	if _, err := fx.r.CreateProject(context.Background(), NewProject{Name: "garage-door", Files: files(), Message: "again"}); err == nil {
		t.Fatal("a second create of the same project succeeded")
	}
}

func TestCreateProjectRefusals(t *testing.T) {
	fx := newCreateFixture(t, true)
	ctx := context.Background()
	for _, name := range []string{"", "a", "Garage", "garage door", "-x", "x-", "a--b", "../x", strings.Repeat("a", 41)} {
		if _, err := fx.r.CreateProject(ctx, NewProject{Name: name, Files: files(), Message: "m"}); !errors.Is(err, ErrBadName) {
			t.Errorf("name %q: err = %v, want ErrBadName", name, err)
		}
	}
	for _, p := range []string{"", "/etc/passwd", "../x", "a/../../x", ".git/config", "docs/.GIT/hooks/pre-commit", `a\b`} {
		if _, err := fx.r.CreateProject(ctx, NewProject{Name: "okname", Files: []File{{Path: p, Content: []byte("x")}}, Message: "m"}); err == nil {
			t.Errorf("file path %q accepted", p)
		}
	}
	if _, err := os.Stat(filepath.Join(fx.cfg.Server.ReposDir, "okname")); err == nil {
		t.Error("a refused create left a directory behind")
	}
	// A repo that exists in Forgejo and has no local clone is not taken over.
	fx.ff.repos["baton/taken"] = true
	if _, err := fx.r.CreateProject(ctx, NewProject{Name: "taken", Files: files(), Message: "m"}); !errors.Is(err, ErrRepoExists) {
		t.Errorf("existing repo: err = %v, want ErrRepoExists", err)
	}
	// An existing project of that name.
	other := filepath.Join(t.TempDir(), "elsewhere")
	if _, err := projects.Sync(fx.db, []projects.Project{{ID: projects.ID(other), Path: other, Name: "clash", Profile: "private", Git: true, Track: projects.TrackTracked}}); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.r.CreateProject(ctx, NewProject{Name: "clash", Files: files(), Message: "m"}); err == nil {
		t.Error("a name used by another project was accepted")
	}
	// A plain directory is not an unfinished new project.
	if err := os.MkdirAll(filepath.Join(fx.cfg.Server.ReposDir, "plain"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.r.CreateProject(ctx, NewProject{Name: "plain", Files: files(), Message: "m"}); !errors.Is(err, ErrDirExists) {
		t.Errorf("plain directory: err = %v, want ErrDirExists", err)
	}
}

// A create that failed at the push is resumed by the next one: nothing is deleted or redone.
func TestCreateProjectResumesAfterFailedPush(t *testing.T) {
	fx := newCreateFixture(t, false) // Forgejo has the repo, but its SSH URL points nowhere yet
	ctx := context.Background()
	np := NewProject{Name: "resume-me", Files: files(), Message: "Create resume-me"}
	if _, err := fx.r.CreateProject(ctx, np); err == nil {
		t.Fatal("create with an unreachable remote succeeded")
	}
	dir := filepath.Join(fx.cfg.Server.ReposDir, "resume-me")
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		t.Fatalf("the failed create removed its directory: %v", err)
	}
	var n int
	if err := fx.db.QueryRow(`SELECT COUNT(*) FROM projects WHERE name = 'resume-me'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a failed create registered a project (%d, %v)", n, err)
	}
	fx.makeBare(t, filepath.Join(fx.bareDir, "baton_resume-me.git")) // the remote becomes reachable
	out, err := fx.r.CreateProject(ctx, np)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got := git(t, filepath.Join(fx.bareDir, "baton_resume-me.git"), "rev-list", "--count", "main"); got != "1" {
		t.Fatalf("commits on Forgejo = %s, want 1", got)
	}
	if _, err := projects.Get(fx.db, out.ProjectID); err != nil {
		t.Fatal(err)
	}
}

// writeFileIn writes a file, making directories.
func writeFileIn(t *testing.T, dir, rel, body string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Create must never overwrite another repo's files: a registered project at the target directory, a
// stray git repository with no main, or the same name in another case are all refused untouched.
func TestCreateProjectNeverTouchesAnExistingRepo(t *testing.T) {
	ctx := context.Background()
	mk := func(fx *createFixture) {
		if err := os.MkdirAll(fx.cfg.Server.ReposDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	np := NewProject{Name: "mine", Files: files(), Message: "Create mine"}

	t.Run("registered project at the directory", func(t *testing.T) {
		fx := newCreateFixture(t, true)
		mk(fx)
		dir := filepath.Join(fx.cfg.Server.ReposDir, "mine")
		git(t, filepath.Dir(dir), "init", "-q", "-b", "main", dir) // MkdirAll is not needed: init creates it
		writeFileIn(t, dir, "README.md", "precious\n")
		git(t, dir, "add", "-A")
		git(t, dir, "-c", "user.name=X", "-c", "user.email=x@example.invalid", "commit", "-q", "-m", "work")
		p := projects.Project{ID: projects.ID(dir), Path: dir, Name: "mine", Profile: "private", Git: true, Track: projects.TrackTracked}
		if _, err := projects.Sync(fx.db, []projects.Project{p}); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.db.Exec(`INSERT INTO project_home (project_id, home, forgejo_repo, clone_url, synced_at, dispatch_hold) VALUES (?, 'server', 'baton/mine', 'x', 1, 0)`, p.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.r.CreateProject(ctx, np); !errors.Is(err, ErrDirExists) {
			t.Fatalf("err = %v, want ErrDirExists", err)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "README.md")); string(b) != "precious\n" {
			t.Fatalf("README.md overwritten: %q", b)
		}
		if git(t, dir, "status", "--porcelain") != "" || git(t, dir, "remote") != "" {
			t.Fatal("the existing repo was touched")
		}
	})

	t.Run("a git directory with no main and its own files", func(t *testing.T) {
		fx := newCreateFixture(t, true)
		mk(fx)
		dir := filepath.Join(fx.cfg.Server.ReposDir, "mine")
		git(t, filepath.Dir(dir), "init", "-q", "-b", "trunk", dir)
		writeFileIn(t, dir, "README.md", "precious\n")
		if _, err := fx.r.CreateProject(ctx, np); !errors.Is(err, ErrDirExists) {
			t.Fatalf("err = %v, want ErrDirExists", err)
		}
		// also on main with an uncommitted README of its own that this create would rewrite
		git(t, dir, "symbolic-ref", "HEAD", "refs/heads/main")
		writeFileIn(t, dir, "OTHER.md", "mine\n")
		if _, err := fx.r.CreateProject(ctx, np); !errors.Is(err, ErrDirExists) {
			t.Fatalf("with a stray file: err = %v, want ErrDirExists", err)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "README.md")); string(b) != "precious\n" {
			t.Fatalf("README.md overwritten: %q", b)
		}
		if git(t, dir, "remote") != "" {
			t.Fatal("a forgejo remote was added to a repo this create did not make")
		}
	})

	t.Run("a single commit by someone else", func(t *testing.T) {
		fx := newCreateFixture(t, true)
		mk(fx)
		dir := filepath.Join(fx.cfg.Server.ReposDir, "mine")
		git(t, filepath.Dir(dir), "init", "-q", "-b", "main", dir)
		writeFileIn(t, dir, "README.md", "precious\n")
		git(t, dir, "add", "-A")
		git(t, dir, "-c", "user.name=X", "-c", "user.email=x@example.invalid", "commit", "-q", "-m", "my own first commit")
		if _, err := fx.r.CreateProject(ctx, np); !errors.Is(err, ErrDirExists) {
			t.Fatalf("err = %v, want ErrDirExists", err)
		}
		if git(t, dir, "remote") != "" {
			t.Fatal("a forgejo remote was added")
		}
	})

	t.Run("name in another case", func(t *testing.T) {
		fx := newCreateFixture(t, true)
		other := filepath.Join(t.TempDir(), "elsewhere")
		if _, err := projects.Sync(fx.db, []projects.Project{{ID: projects.ID(other), Path: other, Name: "MINE", Profile: "private", Git: true, Track: projects.TrackTracked}}); err != nil {
			t.Fatal(err)
		}
		if _, err := fx.r.CreateProject(ctx, np); err == nil {
			t.Fatal("a name used by another project in another case was accepted")
		}
	})
}

// A create whose push worked but whose registration did not is retried to the end: the repo is
// recognised as this create's own, nothing is rewritten and no second commit appears.
func TestCreateProjectRetriesAfterAFailedRegistration(t *testing.T) {
	fx := newCreateFixture(t, true)
	ctx := context.Background()
	np := NewProject{Name: "retry-me", Files: files(), Message: "Create retry-me"}
	out, err := fx.r.CreateProject(ctx, np)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the registration failing after the push: the project rows are gone, or only half there.
	if _, err := fx.db.Exec(`DELETE FROM project_home WHERE project_id = ?`, out.ProjectID); err != nil {
		t.Fatal(err)
	}
	for i, drop := range []bool{true, false} { // first: no project row at all; then: a row without project_home
		if drop {
			if _, err := fx.db.Exec(`DELETE FROM projects WHERE id = ?`, out.ProjectID); err != nil {
				t.Fatal(err)
			}
		}
		before := git(t, out.Dir, "rev-parse", "HEAD")
		again, err := fx.r.CreateProject(ctx, np)
		if err != nil {
			t.Fatalf("retry %d: %v", i, err)
		}
		if git(t, out.Dir, "rev-parse", "HEAD") != before || git(t, out.Dir, "rev-list", "--count", "HEAD") != "1" {
			t.Fatalf("retry %d made a second commit", i)
		}
		if git(t, out.Dir, "status", "--porcelain") != "" {
			t.Fatalf("retry %d left changes", i)
		}
		if _, err := projects.Get(fx.db, again.ProjectID); err != nil {
			t.Fatalf("retry %d did not register: %v", i, err)
		}
		if i == 0 {
			if _, err := fx.db.Exec(`DELETE FROM project_home WHERE project_id = ?`, again.ProjectID); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Once it is a real project, a third create is refused.
	if _, err := fx.r.CreateProject(ctx, np); !errors.Is(err, ErrDirExists) {
		t.Fatalf("create of a finished project: %v", err)
	}
}

// A retry before the push with different files commits them (one commit, nothing left staged).
func TestCreateProjectRetryRewritesFilesIntoTheSingleCommit(t *testing.T) {
	fx := newCreateFixture(t, true)
	ctx := context.Background()
	np := NewProject{Name: "rewrite", Files: files(), Message: "Create rewrite"}
	failPush := true
	fx.r.Syncer.Git = func(ctx context.Context, dir string, args ...string) (string, error) {
		if failPush && len(args) > 0 && args[0] == "push" {
			return "", errors.New("network down")
		}
		return RunGit(ctx, dir, args...)
	}
	if _, err := fx.r.CreateProject(ctx, np); err == nil {
		t.Fatal("create with a failing push succeeded")
	}
	failPush = false
	dir := filepath.Join(fx.cfg.Server.ReposDir, "rewrite")
	if git(t, dir, "rev-list", "--count", "HEAD") != "1" {
		t.Fatal("the failed push left no commit")
	}
	np.Files = []File{{Path: "README.md", Content: []byte("# changed\n")}, {Path: "docs/notes.md", Content: []byte("notes\n")}}
	if _, err := fx.r.CreateProject(ctx, np); err != nil {
		t.Fatal(err)
	}
	if got := git(t, dir, "rev-list", "--count", "HEAD"); got != "1" {
		t.Fatalf("commits = %s, want 1", got)
	}
	if got := git(t, dir, "show", "HEAD:README.md"); got != "# changed" {
		t.Fatalf("committed README = %q", got)
	}
	if git(t, dir, "status", "--porcelain") != "" {
		t.Fatal("rewritten files left uncommitted")
	}
	bare := filepath.Join(fx.bareDir, "baton_rewrite.git")
	if git(t, bare, "rev-parse", "main") != git(t, dir, "rev-parse", "HEAD") {
		t.Fatal("Forgejo's main is not the committed one")
	}
}

// The one commit of an attempt must hold only this create's files: an extra file in a commit with
// the same message makes the directory somebody else's, and nothing is amended or pushed.
func TestCreateProjectRefusesASingleCommitWithAnExtraFile(t *testing.T) {
	fx := newCreateFixture(t, true)
	if err := os.MkdirAll(fx.cfg.Server.ReposDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(fx.cfg.Server.ReposDir, "extra")
	git(t, filepath.Dir(dir), "init", "-q", "-b", "main", dir)
	for _, f := range files() {
		writeFileIn(t, dir, f.Path, string(f.Content))
	}
	writeFileIn(t, dir, "secrets.txt", "mine\n")
	git(t, dir, "add", "-A")
	git(t, dir, "-c", "user.name=X", "-c", "user.email=x@example.invalid", "commit", "-q", "-m", "Create extra")
	head := git(t, dir, "rev-parse", "HEAD")
	_, err := fx.r.CreateProject(context.Background(), NewProject{Name: "extra", Files: files(), Message: "Create extra"})
	if !errors.Is(err, ErrDirExists) || !strings.Contains(err.Error(), "secrets.txt") {
		t.Fatalf("err = %v, want ErrDirExists naming the extra file", err)
	}
	if git(t, dir, "rev-parse", "HEAD") != head || git(t, dir, "remote") != "" {
		t.Fatal("the repository was touched")
	}
}
