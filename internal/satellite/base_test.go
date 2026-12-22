package satellite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/gitsync"
	"baton/internal/projects"
	"baton/internal/state"
)

// An existing repo whose default branch is not main can be adopted from a Mac project that has that branch and
// no main: the preview does not insist on main, the server's answer names the base branch and the push
// carries it.
func TestHomeMoveAdoptsARepoWithAnotherDefaultBranch(t *testing.T) {
	db := newDB(t)
	p := addProject(t, db, "lead-engine", "private")
	f := newFakeExec(t, "server-production-state\nmaster\nfeature\n")
	f.remotes = map[string]string{"origin": "git@git.example.com:home/lead-engine.git"}
	srv := &fakeHome{info: adoptInfo(), base: "server-production-state"}
	m := &Mover{Cfg: testCfg, DB: db, Server: srv, Exec: f.run}
	pv, err := m.Preview(context.Background(), p)
	if err != nil || len(pv.Refusals) > 0 || pv.Adopt == nil {
		t.Fatalf("preview = %+v %v (an adopted repo needs no local main)", pv, err)
	}
	if !strings.Contains(pv.String(), "default branch") {
		t.Errorf("the preview does not say the server works on the default branch:\n%s", pv)
	}
	if _, _, err := m.Move(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if pushes := f.called("push"); len(pushes) != 1 || !slices.Contains(pushes[0], "refs/heads/server-production-state:refs/heads/server-production-state") {
		t.Fatalf("pushes = %v", pushes)
	}
}

// The server's base branch must exist locally before anything is pushed; a created repo still needs main.
func TestHomeMoveRefusesWithoutTheBaseBranch(t *testing.T) {
	t.Run("adopted repo, the Mac lacks its default branch", func(t *testing.T) {
		db := newDB(t)
		p := addProject(t, db, "lead-engine", "private")
		f := newFakeExec(t, "main\nmaster\n")
		f.remotes = map[string]string{"origin": "git@git.example.com:home/lead-engine.git"}
		srv := &fakeHome{info: adoptInfo(), base: "server-production-state"}
		_, _, err := (&Mover{Cfg: testCfg, DB: db, Server: srv, Exec: f.run}).Move(context.Background(), p)
		if err == nil || !strings.Contains(err.Error(), "no local branch server-production-state") || !strings.Contains(err.Error(), "nothing was pushed") {
			t.Fatalf("err = %v", err)
		}
		if len(f.called("push")) != 0 || srv.cloned != 0 {
			t.Errorf("pushed or cloned: %v %+v", f.calls, srv)
		}
		if h, _ := GetHome(db, p.ID); h.Home != HomeLocal {
			t.Errorf("home %+v", h)
		}
	})
	t.Run("a new repo without a main branch is refused in the preview", func(t *testing.T) {
		db := newDB(t)
		p := addProject(t, db, "gamma", "private")
		f := newFakeExec(t, "dev\n")
		pv, err := (&Mover{Cfg: testCfg, DB: db, Server: &fakeHome{}, Exec: f.run}).Preview(context.Background(), p)
		if err != nil || !strings.Contains(strings.Join(pv.Refusals, ";"), "no main branch") {
			t.Fatalf("preview = %+v %v", pv, err)
		}
	})
	t.Run("an older server names no base: main", func(t *testing.T) {
		db := newDB(t)
		p := addProject(t, db, "gamma", "private")
		f := newFakeExec(t, "main\n")
		if _, _, err := (&Mover{Cfg: testCfg, DB: db, Server: &fakeHome{}, Exec: f.run}).Move(context.Background(), p); err != nil {
			t.Fatal(err)
		}
	})
}

// baseRepos adds the optional default-branch lookup and the base-aware clone to fakeRepos.
type baseRepos struct {
	fakeRepos
	base      map[string]string
	baseErr   error
	lookups   int
	cloneBase []string // the base each clone was asked for
}

func (b *baseRepos) DefaultBranch(_ context.Context, owner, name string) (string, error) {
	b.lookups++
	if b.baseErr != nil {
		return "", b.baseErr
	}
	return b.base[strings.ToLower(owner+"/"+name)], nil
}

func (b *baseRepos) CloneProjectBase(ctx context.Context, owner, name, url, base string) (string, error) {
	b.cloneBase = append(b.cloneBase, base)
	return b.CloneProject(ctx, owner, name, url)
}

// The server answers a move with the base branch: the default branch of an adopted repo, main for a repo it
// creates. A repo already adopted on the server itself (no device key) is refused as already there.
func TestHomeMoveAnswersTheBaseBranch(t *testing.T) {
	e := newServerEnv(t)
	e.srv.Cfg.Server.ForgejoAdoptOwners = []string{"home", "Labs"}
	repos := &baseRepos{base: map[string]string{"labs/gamma": "dev"}}
	e.srv.Repos = repos
	var res HomeMoveResponse
	code, body := e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "gamma", LocalID: "gamma", Owner: "labs"})
	if code != http.StatusOK {
		t.Fatalf("adopt move: %d %s", code, body)
	}
	if err := json.Unmarshal(body, &res); err != nil || res.BaseBranch != "dev" || res.Key != "Labs/gamma" {
		t.Fatalf("response %+v %v", res, err)
	}
	code, body = e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "delta", LocalID: "delta"})
	if err := json.Unmarshal(body, &res); code != http.StatusOK || err != nil || res.BaseBranch != "main" {
		t.Fatalf("create move: %d %+v %v", code, res, err)
	}
	// Adopted on the server itself earlier: refused, nothing recorded.
	if _, err := e.db.Exec(`INSERT INTO project_home (project_id, home, forgejo_repo) VALUES ('adopted', 'server', 'home/epsilon')`); err != nil {
		t.Fatal(err)
	}
	code, body = e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "epsilon", LocalID: "epsilon", Owner: "home"})
	if code != http.StatusConflict || !strings.Contains(string(body), "already on the server") {
		t.Fatalf("move of an adopted repo: %d %s", code, body)
	}
	var n int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM home_moves WHERE key = 'home/epsilon'`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d moves recorded for a repo that is homed already", n)
	}
}

// The base the move answered is stored with the pending move and the clone uses it, without asking Forgejo
// again (the default branch may even have changed in between).
func TestHomeCloneUsesTheBaseTheMoveAnswered(t *testing.T) {
	e := newServerEnv(t)
	e.srv.Cfg.Server.ForgejoAdoptOwners = []string{"labs"}
	repos := &baseRepos{base: map[string]string{"labs/gamma": "dev"}}
	e.srv.Repos = repos
	if code, body := e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "gamma", LocalID: "gamma", Owner: "labs"}); code != http.StatusOK {
		t.Fatalf("move: %d %s", code, body)
	}
	var stored string
	if err := e.db.QueryRow(`SELECT base_branch FROM home_moves WHERE key = 'labs/gamma'`).Scan(&stored); err != nil || stored != "dev" {
		t.Fatalf("stored base = %q %v", stored, err)
	}
	repos.base["labs/gamma"] = "release" // changed upstream meanwhile; the clone must not look again
	if code, body := e.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: "labs/gamma"}); code != http.StatusOK {
		t.Fatalf("clone: %d %s", code, body)
	}
	if !slices.Equal(repos.cloneBase, []string{"dev"}) || repos.lookups != 1 {
		t.Fatalf("clone base %v after %d lookups, want [dev] after 1", repos.cloneBase, repos.lookups)
	}
}

// A failed default-branch lookup leaves no pending move behind: it would block the repo until it expired.
func TestHomeMoveLookupFailureRecordsNothing(t *testing.T) {
	e := newServerEnv(t)
	e.srv.Cfg.Server.ForgejoAdoptOwners = []string{"labs"}
	e.srv.Repos = &baseRepos{baseErr: errors.New("forgejo: HTTP 500")}
	code, body := e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "gamma", LocalID: "gamma", Owner: "labs"})
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("move: %d %s", code, body)
	}
	var n int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM home_moves`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d pending moves after a failed lookup", n)
	}
}

// A pending move of the same repo from another device blocks while it is fresh and is replaced once it is
// stale; the same device always replaces its own.
func TestHomeMovePendingFromAnotherDevice(t *testing.T) {
	e := newServerEnv(t)
	e.srv.Cfg.Server.ForgejoAdoptOwners = []string{"labs"}
	e.srv.Repos = &baseRepos{base: map[string]string{"labs/gamma": "dev"}}
	_, token2, err := e.srv.PairDevice("laptop")
	if err != nil {
		t.Fatal(err)
	}
	move := HomeMoveRequest{Name: "gamma", LocalID: "gamma", Owner: "labs"}
	if code, body := e.do(t, http.MethodPost, "/api/sat/home/move", move); code != http.StatusOK {
		t.Fatalf("first move: %d %s", code, body)
	}
	if code, body := e.do(t, http.MethodPost, "/api/sat/home/move", move); code != http.StatusOK { // the same device again
		t.Fatalf("repeat: %d %s", code, body)
	}
	e.now = e.now.Add(10 * time.Minute)
	code, body := doReq(t, e.ts.URL, token2, http.MethodPost, "/api/sat/home/move", move)
	if code != http.StatusConflict || !strings.Contains(string(body), "another device is pending") || !strings.Contains(string(body), "baton home cancel") {
		t.Fatalf("fresh move of another device: %d %s", code, body)
	}
	e.now = e.now.Add(2 * time.Hour)
	if code, body := doReq(t, e.ts.URL, token2, http.MethodPost, "/api/sat/home/move", move); code != http.StatusOK {
		t.Fatalf("stale move replaced: %d %s", code, body)
	}
	var dev string
	if err := e.db.QueryRow(`SELECT device FROM home_moves WHERE key = 'labs/gamma'`).Scan(&dev); err != nil || dev == e.device {
		t.Fatalf("pending move device = %q %v, want the laptop", dev, err)
	}
}

// regRepos registers the clone like gitsync.Repos.CloneProjectBase does (a project_home row, server-homed,
// held) and lets a test act in the middle of the clone.
type regRepos struct {
	baseRepos
	db     *state.DB
	during func()
	err    error
}

func (r *regRepos) CloneProjectBase(ctx context.Context, owner, name, url, base string) (string, error) {
	if r.during != nil {
		r.during()
	}
	if r.err != nil {
		return "", r.err
	}
	pid, err := r.baseRepos.CloneProjectBase(ctx, owner, name, url, base)
	if err != nil {
		return "", err
	}
	if _, err := projects.Sync(r.db, []projects.Project{{ID: pid, Path: "/srv/repos/" + name, Name: name, Profile: "private", Git: true, Remote: true, Track: projects.TrackTracked}}); err != nil {
		return "", err
	}
	if err := projects.SetTrack(r.db, pid, projects.TrackTracked); err != nil {
		return "", err
	}
	_, err = r.db.Exec(`INSERT INTO project_home (project_id, home, forgejo_repo, clone_url, dispatch_hold, base_branch) VALUES (?, 'server', ?, ?, 1, ?)
		ON CONFLICT(project_id) DO UPDATE SET home = 'server', forgejo_repo = excluded.forgejo_repo, dispatch_hold = 1, base_branch = excluded.base_branch`,
		pid, owner+"/"+name, url, base)
	return pid, err
}

func (e *serverEnv) regEnv(t *testing.T) *regRepos {
	t.Helper()
	e.srv.Cfg.Server.ForgejoAdoptOwners = []string{"labs"}
	r := &regRepos{baseRepos: baseRepos{base: map[string]string{"labs/gamma": "dev"}}, db: e.db}
	e.srv.Repos = r
	return r
}

func (e *serverEnv) announce(t *testing.T) {
	t.Helper()
	if code, body := e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "gamma", LocalID: "gamma", Owner: "labs"}); code != http.StatusOK {
		t.Fatalf("move: %d %s", code, body)
	}
}

func (e *serverEnv) cancel(ref string) error {
	_, err := gitsync.CancelMove(e.db, ref, "alex@example.com", e.now)
	return err
}

// While the server clones, the move is marked: it cannot be cancelled (by the CLI or the button), a new
// announcement of the repo is refused, and the mark ends with the clone, whether it succeeded or failed.
func TestHomeCloneMarksTheMoveAndItCannotBeCancelledMeanwhile(t *testing.T) {
	e := newServerEnv(t)
	r := e.regEnv(t)
	e.announce(t)
	if err := e.cancel("labs/gamma"); err != nil { // not cloning yet: cancellable, and the move can be announced again
		t.Fatalf("cancel before the clone: %v", err)
	}
	e.announce(t)

	var during error
	var announceCode int
	r.during = func() {
		during = e.cancel("labs/gamma")
		announceCode, _ = e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "gamma", LocalID: "gamma", Owner: "labs"})
	}
	if code, body := e.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: "labs/gamma"}); code != http.StatusOK {
		t.Fatalf("clone: %d %s", code, body)
	}
	if !errors.Is(during, gitsync.ErrMoveCloning) || !strings.Contains(during.Error(), "try again in a few minutes") {
		t.Fatalf("cancel during the clone = %v, want ErrMoveCloning", during)
	}
	if announceCode != http.StatusConflict {
		t.Fatalf("announce during the clone = %d, want 409", announceCode)
	}
	var pk, home string
	if err := e.db.QueryRow(`SELECT key FROM project_keys WHERE key = 'labs/gamma'`).Scan(&pk); err != nil {
		t.Fatalf("the move was not bound: %v", err)
	}
	if err := e.db.QueryRow(`SELECT home FROM project_home WHERE forgejo_repo = 'labs/gamma'`).Scan(&home); err != nil || home != HomeServer {
		t.Fatalf("home = %q %v", home, err)
	}

	// A failed clone clears the mark: the move can be cancelled again.
	e2 := newServerEnv(t)
	r2 := e2.regEnv(t)
	e2.announce(t)
	r2.err = errors.New("clone failed")
	if code, _ := e2.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: "labs/gamma"}); code != http.StatusBadGateway {
		t.Fatalf("failed clone = %d", code)
	}
	if err := e2.cancel("labs/gamma"); err != nil {
		t.Fatalf("cancel after a failed clone: %v", err)
	}
}

// A cloning mark older than the clone window is a clone that died with its process: the move is cancellable.
func TestStaleCloningMarkIsCancellable(t *testing.T) {
	e := newServerEnv(t)
	e.regEnv(t)
	e.announce(t)
	if _, err := gitsync.MarkCloning(e.db, "labs/gamma", e.device, true, e.now); err != nil {
		t.Fatal(err)
	}
	if err := e.cancel("labs/gamma"); !errors.Is(err, gitsync.ErrMoveCloning) {
		t.Fatalf("cancel while cloning = %v", err)
	}
	moves, err := gitsync.ListPendingMoves(e.db, e.now)
	if err != nil || len(moves) != 1 || !moves[0].Cloning {
		t.Fatalf("moves = %+v %v", moves, err)
	}
	e.now = e.now.Add(gitsync.CloneWindow + time.Minute)
	if moves, _ = gitsync.ListPendingMoves(e.db, e.now); len(moves) != 1 || moves[0].Cloning {
		t.Fatalf("the mark did not expire: %+v", moves)
	}
	if err := e.cancel("labs/gamma"); err != nil {
		t.Fatalf("cancel of a stale cloning mark: %v", err)
	}
}

// If the pending move disappears while the server clones (removed by some other route), the clone's
// registration is undone: no half-homed project, an error that says so, and the move can run again.
func TestHomeCloneUndoesTheRegistrationWhenTheMoveIsGone(t *testing.T) {
	e := newServerEnv(t)
	r := e.regEnv(t)
	e.announce(t)
	r.during = func() { _, _ = e.db.Exec(`DELETE FROM home_moves`) }
	code, body := e.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: "labs/gamma"})
	if code != http.StatusConflict || !strings.Contains(string(body), "removed while the server cloned") || !strings.Contains(string(body), "run the move again") {
		t.Fatalf("clone = %d %s", code, body)
	}
	var home string
	var repo sql.NullString
	var hold int
	if err := e.db.QueryRow(`SELECT home, forgejo_repo, dispatch_hold FROM project_home WHERE project_id = 'srv-gamma'`).Scan(&home, &repo, &hold); err != nil ||
		home == HomeServer || repo.Valid || hold != 1 {
		t.Fatalf("project_home = %q %v hold %d %v: still half-homed (or released)", home, repo, hold, err)
	}
	// The undone project never dispatches: held, untracked, and not selected by the dispatcher's own rule.
	if p, err := projects.Get(e.db, "gamma"); err != nil || p.Track == projects.TrackTracked {
		t.Fatalf("the undone project is still tracked: %+v %v", p, err)
	}
	if !AgentsHeld(e.db, "srv-gamma") {
		t.Fatal("the undone project's agents are not held")
	}
	var n int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM project_keys WHERE key = 'labs/gamma'`).Scan(&n)
	if n != 0 {
		t.Fatal("a device key was recorded")
	}
	// Retry: announce and clone again work (no "already on the server").
	r.during = nil
	e.announce(t)
	if code, body := e.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: "labs/gamma"}); code != http.StatusOK {
		t.Fatalf("retry clone = %d %s", code, body)
	}
	if err := e.db.QueryRow(`SELECT home FROM project_home WHERE project_id = 'srv-gamma'`).Scan(&home); err != nil || home != HomeServer {
		t.Fatalf("after the retry: %q %v", home, err)
	}
}

// Fail closed: in the server role only a project homed on the server and released by the owner may run agents on
// its own. No row, a local home, an undone registration and a held server project are all held.
func TestAgentsHeldFailsClosed(t *testing.T) {
	db := newDB(t)
	for _, q := range []string{
		`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES ('held', 'server', 1)`,
		`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES ('released', 'server', 0)`,
		`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES ('local', 'local', 0)`,
		`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES ('undone', 'local', 1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[string]bool{"held": true, "released": false, "local": true, "undone": true, "no-row": true} {
		if got := AgentsHeld(db, id); got != want {
			t.Errorf("AgentsHeld(%s) = %v, want %v", id, got, want)
		}
	}
	_ = db.Close()
	if !AgentsHeld(db, "released") {
		t.Error("an unreadable home does not hold")
	}
}

// The undo takes back only a registration this request created: a project_home row that existed before the
// clone (a project already homed) stays as it was.
func TestHomeCloneUndoLeavesAnExistingRegistration(t *testing.T) {
	e := newServerEnv(t)
	r := e.regEnv(t)
	e.announce(t)
	if _, err := e.db.Exec(`INSERT INTO project_home (project_id, home, forgejo_repo, dispatch_hold, base_branch) VALUES ('srv-gamma', 'server', 'labs/gamma', 0, 'dev')`); err != nil {
		t.Fatal(err)
	}
	r.during = func() { _, _ = e.db.Exec(`DELETE FROM home_moves`) }
	if code, _ := e.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: "labs/gamma"}); code != http.StatusConflict {
		t.Fatalf("clone = %d, want 409", code)
	}
	var home string
	var hold int
	if err := e.db.QueryRow(`SELECT home, dispatch_hold FROM project_home WHERE project_id = 'srv-gamma'`).Scan(&home, &hold); err != nil || home != HomeServer {
		t.Fatalf("an earlier registration was undone: %q hold %d %v", home, hold, err)
	}
}

// RecordMove never touches a move that is being cloned, whatever its age and under any spelling of the key:
// the write is conditional, so a clone that begins after a caller's check still wins.
func TestRecordMoveRespectsACloneInFlight(t *testing.T) {
	db := newDB(t)
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	old := now.Add(-3 * time.Hour).Unix() // stale by age
	rows := func() string {
		var out []string
		r, err := db.Query(`SELECT key || ':' || device || ':' || cloning_at FROM home_moves ORDER BY key`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		for r.Next() {
			var s string
			_ = r.Scan(&s)
			out = append(out, s)
		}
		return strings.Join(out, " ")
	}
	insert := func(key string, cloning int64) {
		if _, err := db.Exec(`INSERT INTO home_moves (key, device, local_id, created, cloning_at) VALUES (?, 'd1', 'l', ?, ?)`, key, old, cloning); err != nil {
			t.Fatal(err)
		}
	}
	insert("labs/gamma", now.Unix()-30)
	before := rows()
	if err := gitsync.RecordMove(db, "labs/gamma", "d2", "l2", "dev", now); !errors.Is(err, gitsync.ErrMoveCloning) || rows() != before {
		t.Fatalf("another device, same spelling: %v, rows %q", err, rows())
	}
	if err := gitsync.RecordMove(db, "Labs/Gamma", "d2", "l2", "dev", now); !errors.Is(err, gitsync.ErrMoveCloning) || rows() != before {
		t.Fatalf("another spelling: %v, rows %q", err, rows())
	}
	// The clone window passed: the mark is a dead clone's, the move is replaced.
	if err := gitsync.RecordMove(db, "Labs/Gamma", "d2", "l2", "dev", now.Add(gitsync.CloneWindow+time.Minute)); err != nil {
		t.Fatalf("after the window: %v", err)
	}
	if got := rows(); got != "Labs/Gamma:d2:0" {
		t.Fatalf("rows after the replacement = %q", got)
	}
}

// The announce of another device while a clone runs, even over a move that is stale by age, is refused and
// leaves the move to the device that is being cloned for.
func TestHomeMoveFromAnotherDeviceDuringACloneIsRefused(t *testing.T) {
	e := newServerEnv(t)
	r := e.regEnv(t)
	e.announce(t)
	_, token2, err := e.srv.PairDevice("laptop")
	if err != nil {
		t.Fatal(err)
	}
	var code int
	r.during = func() {
		_, _ = e.db.Exec(`UPDATE home_moves SET created = ?`, e.now.Add(-5*time.Hour).Unix()) // stale by age, yet cloning
		code, _ = doReq(t, e.ts.URL, token2, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "gamma", LocalID: "gamma", Owner: "labs"})
	}
	if c, body := e.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: "labs/gamma"}); c != http.StatusOK {
		t.Fatalf("clone: %d %s", c, body)
	}
	if code != http.StatusConflict {
		t.Fatalf("the other device's announce during the clone = %d, want 409", code)
	}
	var dev string
	if err := e.db.QueryRow(`SELECT device FROM project_keys WHERE key = 'labs/gamma'`).Scan(&dev); err != nil || dev != e.device {
		t.Fatalf("the repo is bound to %q %v, want the Mac that was cloned for", dev, err)
	}
}
