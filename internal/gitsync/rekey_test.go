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

// rekeyEnv is a server clone of baton/x (bare oldBare) and a second repo
// home/x (bare newBare) the project may move to.
type rekeyEnv struct {
	t                  *testing.T
	db                 *state.DB
	rk                 *Rekeyer
	ff                 *fakeForgejo
	clone, oldBare     string
	newBare            string
	projectID, tmpRoot string
}

func newRekeyEnv(t *testing.T, newRepoExists bool) *rekeyEnv {
	t.Helper()
	root := t.TempDir()
	x := &rekeyEnv{t: t, tmpRoot: root, oldBare: filepath.Join(root, "old.git"), newBare: filepath.Join(root, "new.git"), clone: filepath.Join(root, "repos", "x")}
	seedBare(t, x.oldBare, "# x\n")
	if newRepoExists {
		git(t, root, "clone", "-q", "--bare", x.oldBare, x.newBare)
	}
	if err := os.MkdirAll(filepath.Dir(x.clone), 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, root, "clone", "-q", "--origin", Remote, x.oldBare, x.clone)

	x.ff = &fakeForgejo{repos: map[string]bool{"baton/x": true}, ssh: func(key string) string {
		if key == "home/x" {
			return x.newBare
		}
		return x.oldBare
	}}
	if newRepoExists {
		x.ff.repos["home/x"] = true
	}
	srv := httptest.NewServer(x.ff.handler(t))
	t.Cleanup(srv.Close)
	db, err := state.Open(filepath.Join(root, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	x.db = db
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.Server.ReposDir = filepath.Join(root, "repos")
	cfg.Server.ForgejoAdoptOwners = []string{"home"}
	p := projects.Project{ID: projects.ID(x.clone), Path: x.clone, Name: "x", Profile: "private", Git: true, Remote: true, Track: projects.TrackTracked}
	if _, err := projects.Sync(db, []projects.Project{p}); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetTrack(db, p.ID, projects.TrackTracked); err != nil {
		t.Fatal(err)
	}
	x.projectID = p.ID
	for _, q := range []string{
		`INSERT INTO project_home (project_id, home, forgejo_repo, clone_url) VALUES ('` + p.ID + `', 'server', 'baton/x', '` + x.oldBare + `')`,
		`INSERT INTO project_keys (key, device, local_id, project_id) VALUES ('baton/x', 'd-mac', 'mac-x', '` + p.ID + `')`,
		`INSERT INTO sat_commands (id, device, project_key, kind, payload, created, acked) VALUES ('c1', 'd-mac', 'baton/x', 'move', '{}', 1, 0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	x.rk = &Rekeyer{DB: db, Syncer: &Syncer{DB: db, Cfg: cfg}, AdoptOwners: []string{"home"}, CreateOwner: "baton",
		Forgejo: func() (Forgejo, error) {
			return Forgejo{URL: srv.URL, Owner: "baton", Token: "s3cret", HTTP: srv.Client()}, nil
		}}
	return x
}

// commitIn adds a commit to the working clone (or to a temp clone of bare).
func commitIn(t *testing.T, dir, file, body string) {
	t.Helper()
	writeFile(t, dir, file, body)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "add "+file)
}

// commitToBare pushes one new commit to a bare repo through a temp clone.
func commitToBare(t *testing.T, bare, file string) {
	t.Helper()
	w := t.TempDir()
	git(t, w, "clone", "-q", bare, filepath.Join(w, "c"))
	commitIn(t, filepath.Join(w, "c"), file, file+"\n")
	git(t, filepath.Join(w, "c"), "push", "-q", "origin", "main")
}

func (x *rekeyEnv) key() (home, key string) {
	x.t.Helper()
	if err := x.db.QueryRow(`SELECT forgejo_repo FROM project_home WHERE project_id = ?`, x.projectID).Scan(&home); err != nil {
		x.t.Fatal(err)
	}
	if err := x.db.QueryRow(`SELECT key FROM project_keys WHERE project_id = ?`, x.projectID).Scan(&key); err != nil {
		x.t.Fatal(err)
	}
	return home, key
}

func (x *rekeyEnv) unchanged() {
	x.t.Helper()
	if h, k := x.key(); h != "baton/x" || k != "baton/x" {
		x.t.Errorf("key changed: project_home %q, project_keys %q", h, k)
	}
	if got := git(x.t, x.clone, "remote", "get-url", Remote); got != x.oldBare {
		x.t.Errorf("forgejo remote changed to %q", got)
	}
}

func TestRekeyFastForwardPushesCloneToTarget(t *testing.T) {
	x := newRekeyEnv(t, true)
	commitIn(t, x.clone, "new.txt", "new\n") // the clone is ahead of home/x
	git(t, x.clone, "branch", "feature")
	git(t, x.clone, "branch", "baton/T-1-run")

	// Preview changes nothing.
	rep, err := x.rk.Rekey(context.Background(), "x", "home/x", false)
	if err != nil || rep.Applied || rep.Relation != RelPush || rep.Ahead != 1 {
		t.Fatalf("preview = %+v %v", rep, err)
	}
	x.unchanged()
	if _, err := os.Stat(filepath.Join(x.newBare, "refs", "heads", "feature")); err == nil {
		t.Fatal("preview pushed")
	}

	rep, err = x.rk.Rekey(context.Background(), "baton/x", "HOME/x", true)
	if err != nil || !rep.Applied || rep.NewKey != "home/x" {
		t.Fatalf("rekey = %+v %v", rep, err)
	}
	if want, got := git(t, x.clone, "rev-parse", "main"), git(t, x.newBare, "rev-parse", "main"); want != got {
		t.Errorf("target main %s, clone main %s", got, want)
	}
	if git(t, x.newBare, "rev-parse", "--verify", "feature") == "" {
		t.Error("feature branch not pushed")
	}
	if out, _ := gitMaybe(x.newBare, "rev-parse", "--verify", "--quiet", "baton/T-1-run"); out != "" {
		t.Error("a baton/* branch was pushed")
	}
	if got := git(t, x.clone, "remote", "get-url", Remote); got != x.newBare {
		t.Errorf("forgejo remote %q, want %q", got, x.newBare)
	}
	if h, k := x.key(); h != "home/x" || k != "home/x" {
		t.Errorf("project_home %q, project_keys %q", h, k)
	}
	var url, cmdKey string
	_ = x.db.QueryRow(`SELECT clone_url FROM project_home WHERE project_id = ?`, x.projectID).Scan(&url)
	_ = x.db.QueryRow(`SELECT project_key FROM sat_commands WHERE id = 'c1'`).Scan(&cmdKey)
	if url != x.newBare || cmdKey != "home/x" {
		t.Errorf("clone_url %q, queued command key %q", url, cmdKey)
	}
	var n int
	_ = x.db.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = 'home' AND project_id = ? AND text LIKE '%baton/x%home/x%'`, x.projectID).Scan(&n)
	if n != 1 {
		t.Errorf("audit events: %d", n)
	}
	// The bot is not admin of baton/x: the manual step is printed, nothing archived.
	if !strings.Contains(rep.Archive, "by hand") || x.ff.archived["baton/x"] {
		t.Errorf("archive = %q archived=%v", rep.Archive, x.ff.archived)
	}
	if refs := git(t, x.clone, "for-each-ref", "refs/rekey-target/"); refs != "" {
		t.Errorf("temporary refs left: %s", refs)
	}
}

func gitMaybe(dir string, args ...string) (string, error) {
	return RunGit(context.Background(), dir, args...)
}

func TestRekeyFastForwardsCloneWhenTargetIsAhead(t *testing.T) {
	x := newRekeyEnv(t, true)
	commitToBare(t, x.newBare, "helper.txt") // A bot pushed a PR merge to home/x
	rep, err := x.rk.Rekey(context.Background(), "x", "home/x", true)
	if err != nil || rep.Relation != RelPull || !rep.Applied {
		t.Fatalf("rekey = %+v %v", rep, err)
	}
	if want, got := git(t, x.newBare, "rev-parse", "main"), git(t, x.clone, "rev-parse", "main"); want != got {
		t.Errorf("clone main %s, target main %s", got, want)
	}
	if _, err := os.Stat(filepath.Join(x.clone, "helper.txt")); err != nil {
		t.Errorf("working tree not fast-forwarded: %v", err)
	}
	if h, _ := x.key(); h != "home/x" {
		t.Errorf("project_home %q", h)
	}
}

func TestRekeyRefusesDivergedMain(t *testing.T) {
	x := newRekeyEnv(t, true)
	commitToBare(t, x.newBare, "theirs.txt")
	commitIn(t, x.clone, "ours.txt", "ours\n")
	rep, err := x.rk.Rekey(context.Background(), "x", "home/x", true)
	if !errors.Is(err, ErrRekeyRefused) || rep.Applied {
		t.Fatalf("rekey = %+v %v, want a refusal", rep, err)
	}
	joined := strings.Join(rep.Refusals, " ")
	for _, want := range []string{"diverged", "1 commit(s) the target lacks", "add ours.txt", "add theirs.txt", "never forces"} {
		if !strings.Contains(joined, want) {
			t.Errorf("refusal lacks %q: %s", want, joined)
		}
	}
	x.unchanged()
	if _, err := os.Stat(filepath.Join(x.clone, "theirs.txt")); err == nil {
		t.Error("the clone was changed")
	}
}

func TestRekeyRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, target, want string
		setup              func(x *rekeyEnv)
	}{
		{"target repo missing", "home/x", "not found", func(x *rekeyEnv) { delete(x.ff.repos, "home/x") }},
		{"target archived", "home/x", "archived", func(x *rekeyEnv) { x.ff.archived = map[string]bool{"home/x": true} }},
		{"bot cannot push", "home/x", "no push permission", func(x *rekeyEnv) { x.ff.readOnly = map[string]bool{"home/x": true} }},
		{"owner not allow-listed", "other/x", "forgejo_adopt_owners", nil},
		{"malformed target", "home", "want <owner>/<repo name>", nil},
		{"same repo", "baton/x", "forgejo_adopt_owners", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newRekeyEnv(t, true)
			if tc.setup != nil {
				tc.setup(x)
			}
			_, err := x.rk.Rekey(context.Background(), "x", tc.target, true)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			x.unchanged()
		})
	}
	t.Run("target key bound to another project", func(t *testing.T) {
		x := newRekeyEnv(t, true)
		if _, err := x.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES ('home/x', 'd-mac', 'other', 'p-other')`); err != nil {
			t.Fatal(err)
		}
		if _, err := x.rk.Rekey(context.Background(), "x", "home/x", true); err == nil || !strings.Contains(err.Error(), "already bound") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("project not homed on the server", func(t *testing.T) {
		x := newRekeyEnv(t, true)
		if _, err := x.db.Exec(`UPDATE project_home SET home = 'local'`); err != nil {
			t.Fatal(err)
		}
		if _, err := x.rk.Rekey(context.Background(), "x", "home/x", true); err == nil || !strings.Contains(err.Error(), "not homed") {
			t.Fatalf("err = %v", err)
		}
	})
}

// An empty target repo gets main; with admin rights the old repo is archived.
func TestRekeyEmptyTargetAndArchive(t *testing.T) {
	x := newRekeyEnv(t, false)
	if err := os.MkdirAll(x.newBare, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, x.newBare, "init", "-q", "--bare", "-b", "main")
	x.ff.repos["home/x"] = true
	x.ff.admin = map[string]bool{"baton/x": true}
	rep, err := x.rk.Rekey(context.Background(), "x", "home/x", true)
	if err != nil || rep.Relation != RelEmpty || !rep.Applied {
		t.Fatalf("rekey = %+v %v", rep, err)
	}
	if want, got := git(t, x.clone, "rev-parse", "main"), git(t, x.newBare, "rev-parse", "main"); want != got {
		t.Errorf("target main %s, want %s", got, want)
	}
	if !x.ff.archived["baton/x"] || !strings.Contains(rep.Archive, "archived baton/x") {
		t.Errorf("old repo not archived: %q %v", rep.Archive, x.ff.archived)
	}
}

// Forgejo treats home/X and home/x as one repo: a target spelled differently
// finds it, the key takes Forgejo's own spelling, and a key bound under another
// spelling (project_keys or project_home) is refused.
func TestRekeyCaseInsensitive(t *testing.T) {
	t.Run("the key takes Forgejo's spelling", func(t *testing.T) {
		x := newRekeyEnv(t, true)
		delete(x.ff.repos, "home/x")
		x.ff.repos["home/Xray"] = true
		x.ff.ssh = func(key string) string {
			if strings.EqualFold(key, "home/Xray") {
				return x.newBare
			}
			return x.oldBare
		}
		rep, err := x.rk.Rekey(context.Background(), "x", "HOME/xray", true)
		if err != nil || rep.NewKey != "home/Xray" {
			t.Fatalf("rekey = %+v %v", rep, err)
		}
		if h, k := x.key(); h != "home/Xray" || k != "home/Xray" {
			t.Errorf("project_home %q, project_keys %q", h, k)
		}
	})
	t.Run("bound under another case in project_keys", func(t *testing.T) {
		x := newRekeyEnv(t, true)
		if _, err := x.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES ('Home/X', 'd-mac', 'other', 'p-other')`); err != nil {
			t.Fatal(err)
		}
		if _, err := x.rk.Rekey(context.Background(), "x", "home/x", true); err == nil || !strings.Contains(err.Error(), "already bound") {
			t.Fatalf("err = %v", err)
		}
		x.unchanged()
	})
	t.Run("bound under another case in project_home only", func(t *testing.T) {
		x := newRekeyEnv(t, true)
		if _, err := x.db.Exec(`INSERT INTO project_home (project_id, home, forgejo_repo) VALUES ('p-other', 'server', 'HOME/x')`); err != nil {
			t.Fatal(err)
		}
		if _, err := x.rk.Rekey(context.Background(), "x", "home/x", true); err == nil || !strings.Contains(err.Error(), "already bound") {
			t.Fatalf("err = %v", err)
		}
		x.unchanged()
	})
	t.Run("the old repo is archived by its stored owner and name, whatever the case", func(t *testing.T) {
		x := newRekeyEnv(t, true)
		x.ff.admin = map[string]bool{"baton/x": true}
		x.rk.CreateOwner = "BATON"
		rep, err := x.rk.Rekey(context.Background(), "x", "home/x", true)
		if err != nil || !x.ff.archived["baton/x"] {
			t.Fatalf("rekey = %+v %v archived=%v", rep, err, x.ff.archived)
		}
	})
	t.Run("a malformed target is refused with the shared name rules", func(t *testing.T) {
		x := newRekeyEnv(t, true)
		for _, bad := range []string{"home/x.git", "home/.x", "home/-x", "home/x y", "-home/x", "home/x/y", "home/"} {
			if _, err := x.rk.Rekey(context.Background(), "x", bad, true); err == nil || !strings.Contains(err.Error(), "want <owner>/<repo name>") {
				t.Errorf("%q: err = %v", bad, err)
			}
		}
	})
}

// If recording the rekey fails after the remote was switched, the remote is
// put back and the key is unchanged; the push to the target is not undone
// (it was a plain fast-forward).
func TestRekeyDBFailureRestoresRemote(t *testing.T) {
	x := newRekeyEnv(t, true)
	commitIn(t, x.clone, "new.txt", "new\n")
	if _, err := x.db.Exec(`CREATE TRIGGER no_rekey BEFORE UPDATE ON project_home BEGIN SELECT RAISE(ABORT, 'boom'); END`); err != nil {
		t.Fatal(err)
	}
	rep, err := x.rk.Rekey(context.Background(), "x", "home/x", true)
	if err == nil || rep.Applied || !strings.Contains(err.Error(), "remote was put back") {
		t.Fatalf("rekey = %+v %v, want a failure that says the remote was put back", rep, err)
	}
	x.unchanged()
	var cmdKey string
	_ = x.db.QueryRow(`SELECT project_key FROM sat_commands WHERE id = 'c1'`).Scan(&cmdKey)
	if cmdKey != "baton/x" {
		t.Errorf("queued command key %q after a rolled-back transaction", cmdKey)
	}
}
