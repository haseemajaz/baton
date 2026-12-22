package satellite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"baton/internal/state"
)

// fakeExec answers the git and gitleaks calls of a home move and records them.
type fakeExec struct {
	branches string
	status   string
	gitDir   string
	remote   string            // "" = no forgejo remote
	remotes  map[string]string // remotes listed by `git remote`, by name
	gitleaks error
	pushErr  error  // push fails with it
	pushOut  string // and prints this
	calls    [][]string
}

func newFakeExec(t *testing.T, branches string) *fakeExec {
	return &fakeExec{branches: branches, gitDir: t.TempDir()}
}

func (f *fakeExec) run(_ context.Context, _ string, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	if name == "gitleaks" {
		return nil, f.gitleaks
	}
	if name != "git" {
		return nil, fmt.Errorf("unexpected program %s", name)
	}
	switch args[0] {
	case "status":
		return []byte(f.status), nil
	case "rev-parse":
		return []byte(f.gitDir + "\n"), nil
	case "for-each-ref": // %(refname): full ref names
		var out strings.Builder
		for _, l := range strings.Fields(f.branches) {
			if !strings.HasPrefix(l, "refs/") {
				l = "refs/heads/" + l
			}
			out.WriteString(l + "\n")
		}
		return []byte(out.String()), nil
	case "remote":
		switch {
		case len(args) == 1: // list
			var out strings.Builder
			for n := range f.remotes {
				out.WriteString(n + "\n")
			}
			return []byte(out.String()), nil
		case args[1] == "get-url":
			if u, ok := f.remotes[args[2]]; ok {
				return []byte(u + "\n"), nil
			}
			if args[2] == "forgejo" && f.remote != "" {
				return []byte(f.remote + "\n"), nil
			}
			return []byte("error: No such remote '" + args[2] + "'"), errors.New("exit status 2")
		}
		return nil, nil
	case "push":
		return []byte(f.pushOut), f.pushErr
	}
	return nil, fmt.Errorf("unexpected git %v", args)
}

func (f *fakeExec) called(sub string) [][]string {
	var out [][]string
	for _, c := range f.calls {
		if len(c) > 1 && c[0] == "git" && c[1] == sub {
			out = append(out, c)
		}
	}
	return out
}

// fakeHome is the server side of a move.
type fakeHome struct {
	ensured, cloned, infos int
	names                  []string // the repo names asked for
	owners                 []string // the owners asked for ("" = create)
	info                   HomeInfo
	infoErr                error
	cloneURL               string // when set, EnsureHome answers this clone URL
	base                   string // when set, EnsureHome answers this base branch
}

func (f *fakeHome) HomeInfo(context.Context) (HomeInfo, error) {
	f.infos++
	info := f.info
	if info.Hosts == nil {
		info.Hosts = []string{"forgejo.test"} // the host of the URLs EnsureHome answers
	}
	return info, f.infoErr
}

func (f *fakeHome) EnsureHome(_ context.Context, owner, name, _ string) (HomeMoveResponse, error) {
	f.ensured++
	f.names = append(f.names, name)
	f.owners = append(f.owners, owner)
	if owner == "" {
		owner = "baton"
	}
	url := "ssh://git@forgejo.test/" + owner + "/" + name + ".git"
	if f.cloneURL != "" {
		url = f.cloneURL
	}
	return HomeMoveResponse{Key: owner + "/" + name, CloneURL: url, BaseBranch: f.base}, nil
}

func (f *fakeHome) CloneHome(_ context.Context, key string) (HomeCloneResponse, error) {
	f.cloned++
	return HomeCloneResponse{Key: key, ProjectID: "srv"}, nil
}

func addRun(t *testing.T, db *state.DB, projectID, st string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started)
		VALUES (?, ?, 'T-1', 'claude', 'm', 'm', 'baton/T-1', 'main', '/tmp/wt', ?, 1)`, "r-"+st, projectID, st); err != nil {
		t.Fatal(err)
	}
}

func TestHomeMoveRefusals(t *testing.T) {
	cases := []struct {
		name    string
		profile string
		setup   func(t *testing.T, db *state.DB, id string, f *fakeExec)
		want    string // "" = no refusal
	}{
		{"clean", "private", nil, ""},
		{"work", "work", nil, "work projects (profile work) stay on this machine"},
		{"already on the server", "private", func(t *testing.T, db *state.DB, id string, _ *fakeExec) {
			if err := setHome(db, id, HomeServer, "baton/x"); err != nil {
				t.Fatal(err)
			}
		}, "already homed on the server"},
		{"active run", "private", func(t *testing.T, db *state.DB, id string, _ *fakeExec) { addRun(t, db, id, "running") }, "is running"},
		{"In review run", "private", func(t *testing.T, db *state.DB, id string, _ *fakeExec) { addRun(t, db, id, "review") }, "is review"},
		{"dirty tree", "private", func(_ *testing.T, _ *state.DB, _ string, f *fakeExec) { f.status = " M main.go\n" }, "uncommitted changes"},
		{"merge in progress", "private", func(t *testing.T, _ *state.DB, _ string, f *fakeExec) {
			if err := os.WriteFile(filepath.Join(f.gitDir, "MERGE_HEAD"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "merge in progress"},
		{"rebase in progress", "private", func(t *testing.T, _ *state.DB, _ string, f *fakeExec) {
			if err := os.Mkdir(filepath.Join(f.gitDir, "rebase-merge"), 0o700); err != nil {
				t.Fatal(err)
			}
		}, "rebase in progress"},
		{"gitleaks findings", "private", func(_ *testing.T, _ *state.DB, _ string, f *fakeExec) { f.gitleaks = errors.New("exit status 1") }, "gitleaks found secrets"},
		{"gitleaks missing", "private", func(_ *testing.T, _ *state.DB, _ string, f *fakeExec) {
			f.gitleaks = fmt.Errorf("exec: %w", exec.ErrNotFound)
		}, "gitleaks is not installed"},
		{"no main branch", "private", func(_ *testing.T, _ *state.DB, _ string, f *fakeExec) { f.branches = "master\n" }, "no main branch"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db := newDB(t)
			p := addProject(t, db, "gamma", c.profile)
			f := newFakeExec(t, "main\nfeature\n")
			if c.setup != nil {
				c.setup(t, db, p.ID, f)
			}
			srv := &fakeHome{}
			m := &Mover{Cfg: testCfg, DB: db, Server: srv, Exec: f.run}
			pv, err := m.Preview(context.Background(), p)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(pv.Refusals, "; ")
			if c.want == "" {
				if got != "" {
					t.Fatalf("refused: %s", got)
				}
				return
			}
			if !strings.Contains(got, c.want) {
				t.Fatalf("refusals %q, want %q", got, c.want)
			}
			if _, _, err := m.Move(context.Background(), p); !errors.Is(err, ErrMoveRefused) {
				t.Fatalf("move: %v", err)
			}
			if srv.ensured+srv.cloned != 0 || len(f.called("push")) != 0 || slices.ContainsFunc(f.called("remote"), func(c []string) bool { return len(c) > 2 && c[2] == "add" }) {
				t.Errorf("a refused move acted: server %+v, calls %v", srv, f.calls)
			}
		})
	}
	t.Run("gitleaks scans the whole history, redacted", func(t *testing.T) {
		db := newDB(t)
		p := addProject(t, db, "gamma", "private")
		f := newFakeExec(t, "main\n")
		if _, err := (&Mover{Cfg: testCfg, DB: db, Exec: f.run}).Preview(context.Background(), p); err != nil {
			t.Fatal(err)
		}
		var gl []string
		for _, c := range f.calls {
			if c[0] == "gitleaks" {
				gl = c
			}
		}
		if !slices.Contains(gl, "--log-opts=--all") || !slices.Contains(gl, "--redact") || !slices.Contains(gl, "detect") {
			t.Errorf("gitleaks call %v", gl)
		}
	})
}

func TestHomeMovePushesNoBatonBranches(t *testing.T) {
	db := newDB(t)
	p := addProject(t, db, "gamma", "private")
	f := newFakeExec(t, "baton/T-1-fix\nfeature/x\nmain\nbaton/T-2\n")
	srv := &fakeHome{}
	m := &Mover{Cfg: testCfg, DB: db, Server: srv, Exec: f.run}
	pv, res, err := m.Move(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Key != "baton/gamma" || srv.cloned != 1 {
		t.Errorf("result %+v, server %+v", res, srv)
	}
	if !slices.Equal(pv.Skipped, []string{"baton/T-1-fix", "baton/T-2"}) {
		t.Errorf("skipped %v", pv.Skipped)
	}
	pushes := f.called("push")
	// main goes alone first: Forgejo takes the first branch of an empty repo as its default (T-101).
	if len(pushes) != 2 ||
		!slices.Equal(pushes[0], []string{"git", "push", "--atomic", "forgejo", "refs/heads/main:refs/heads/main"}) ||
		!slices.Equal(pushes[1], []string{"git", "push", "--atomic", "forgejo", "refs/heads/feature/x:refs/heads/feature/x"}) {
		t.Fatalf("pushes %v", pushes)
	}
	for _, a := range slices.Concat(pushes...) {
		if strings.Contains(a, "baton/") || strings.HasPrefix(a, "+") || strings.HasPrefix(a, "-f") || a == "--force" || a == "--mirror" || a == "--all" {
			t.Errorf("push argument %q", a)
		}
	}
	adds := f.called("remote")
	if !slices.ContainsFunc(adds, func(c []string) bool {
		return slices.Equal(c, []string{"git", "remote", "add", "forgejo", "ssh://git@forgejo.test/baton/gamma.git"})
	}) {
		t.Errorf("remote calls %v", adds)
	}
	if h, _ := GetHome(db, p.ID); h.Home != HomeServer || h.ForgejoRepo != "baton/gamma" {
		t.Errorf("home %+v", h)
	}

	t.Run("a forgejo remote elsewhere stops before the push", func(t *testing.T) {
		db := newDB(t)
		p := addProject(t, db, "gamma", "private")
		f := newFakeExec(t, "main\n")
		f.remote = "ssh://elsewhere/gamma.git"
		srv := &fakeHome{}
		if _, _, err := (&Mover{Cfg: testCfg, DB: db, Server: srv, Exec: f.run}).Move(context.Background(), p); err == nil {
			t.Fatal("moved despite a foreign forgejo remote")
		}
		if len(f.called("push")) != 0 || srv.cloned != 0 {
			t.Errorf("pushed or cloned: %v %+v", f.calls, srv)
		}
		if h, _ := GetHome(db, p.ID); h.Home != HomeLocal {
			t.Errorf("home %+v", h)
		}
	})
}

// A nested project name ("group/project") reaches the server as a plain
// repo name, the one the server's check accepts (T-19).
func TestHomeMoveNestedProjectName(t *testing.T) {
	db := newDB(t)
	p := addProject(t, db, "side-projects/tvTweaks", "private")
	f := newFakeExec(t, "main\n")
	srv := &fakeHome{}
	pv, res, err := (&Mover{Cfg: testCfg, DB: db, Server: srv, Exec: f.run}).Move(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	const want = "side-projects-tvTweaks"
	if !slices.Equal(srv.names, []string{want}) || !repoNameRe.MatchString(srv.names[0]) {
		t.Errorf("EnsureHome got %v, want %q", srv.names, want)
	}
	if res.Key != "baton/"+want || pv.Repo != want {
		t.Errorf("key %q, preview repo %q", res.Key, pv.Repo)
	}
	if !strings.Contains(pv.String(), "forgejo repo name: "+want+"\n") {
		t.Errorf("preview does not show the repo name:\n%s", pv)
	}
	if h, _ := GetHome(db, p.ID); h.Home != HomeServer || h.ForgejoRepo != "baton/"+want {
		t.Errorf("home %+v", h)
	}
}

// TestAgentsHeld: fail closed (T-49): only a project homed on the server and released is not held; a
// local project (an undone registration, say), a project without a row and an unreadable home are held.
func TestAgentsHeld(t *testing.T) {
	db := newDB(t)
	tests := []struct {
		name, home string
		hold       int
		want       bool
	}{
		{"server, held", HomeServer, 1, true},
		{"server, allowed", HomeServer, 0, false},
		{"local, hold flag set", HomeLocal, 1, true},
		{"local, no hold flag", HomeLocal, 0, true},
	}
	for _, tc := range tests {
		if _, err := db.Exec(`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES (?, ?, ?)`, tc.name, tc.home, tc.hold); err != nil {
			t.Fatal(err)
		}
		if got := AgentsHeld(db, tc.name); got != tc.want {
			t.Errorf("%s: AgentsHeld = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !AgentsHeld(db, "no-row") {
		t.Error("a project without a row is not held")
	}
	_ = db.Close()
	if !AgentsHeld(db, "server, allowed") {
		t.Error("an unreadable home must hold (fail closed)")
	}
}
