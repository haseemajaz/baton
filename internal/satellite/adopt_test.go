package satellite

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/projects"
)

func TestParseRemote(t *testing.T) {
	cases := []struct {
		url       string
		host      string
		owner     string
		name      string
		wantParse bool
	}{
		{"git@git.example.com:home/lead_engine.git", "git.example.com", "home", "lead_engine", true},
		{"ssh://git@git.example.com:2222/home/lead_engine.git", "git.example.com", "home", "lead_engine", true},
		{"https://git.example.com/labs/Labs_2026", "git.example.com", "labs", "Labs_2026", true},
		{"https://GIT.Example.com/home/x.git/", "git.example.com", "home", "x", true},
		{"git.example.com:home/x", "git.example.com", "home", "x", true},
		{"/Users/m/repos/home/x.git", "", "", "", false},
		{"../home/x", "", "", "", false},
		{"https://git.example.com/home", "", "", "", false},
		{"https://git.example.com/a/b/c.git", "", "", "", false},
		{"https://git.example.com/-x/y.git", "", "", "", false},
		{"https://git.example.com/home/..", "", "", "", false},
		{"ext::sh -c evil", "", "", "", false},
		{"", "", "", "", false},
	}
	for _, c := range cases {
		got, ok := parseRemote(c.url)
		if ok != c.wantParse || (ok && (got.Host != c.host || got.Owner != c.owner || got.Name != c.name)) {
			t.Errorf("parseRemote(%q) = %+v %v, want %s %s/%s %v", c.url, got, ok, c.host, c.owner, c.name, c.wantParse)
		}
	}
}

func TestFindAdoptTarget(t *testing.T) {
	info := HomeInfo{Hosts: []string{"git.example.com", "ssh.example.com", "forgejo.test"}, Owner: "baton", AdoptOwners: []string{"home", "labs"}}
	cases := []struct {
		name    string
		remotes map[string]string
		want    string // owner/name@remote, "" = none
		err     string
	}{
		{"origin in an adopt org", map[string]string{"origin": "git@git.example.com:home/x.git"}, "home/x@origin", ""},
		{"ssh host differs from the web host", map[string]string{"origin": "ssh://git@ssh.example.com:2222/labs/y.git"}, "labs/y@origin", ""},
		{"owner case follows the server's spelling", map[string]string{"home": "https://git.example.com/HOME/x"}, "home/x@home", ""},
		{"another host is ignored", map[string]string{"origin": "git@github.com:home/x.git"}, "", ""},
		{"look-alike host is ignored", map[string]string{"origin": "git@git.example.com.evil.net:home/x.git"}, "", ""},
		{"an org that is not adopted is ignored", map[string]string{"origin": "git@git.example.com:ops/x.git"}, "", ""},
		{"the create org is not adopted", map[string]string{"origin": "git@git.example.com:baton/x.git"}, "", ""},
		{"two remotes, one repo", map[string]string{"origin": "git@git.example.com:home/x.git", "backup": "https://git.example.com/home/x"}, "home/x@backup", ""},
		{"two remotes, two repos", map[string]string{"origin": "git@git.example.com:home/x.git", "other": "git@git.example.com:labs/y.git"}, "", "several adoptable"},
		{"no remotes", nil, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := findAdoptTarget(info, c.remotes)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("err = %v, want %q", err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			s := ""
			if got != nil {
				s = got.Owner + "/" + got.Name + "@" + got.Remote
			}
			if s != c.want {
				t.Errorf("got %q, want %q", s, c.want)
			}
		})
	}
}

func adoptInfo() HomeInfo {
	return HomeInfo{Hosts: []string{"git.example.com", "forgejo.test"}, Owner: "baton", AdoptOwners: []string{"home", "labs"}}
}

// A project whose origin is on the server's Forgejo in an adopt org is moved
// onto that repo: nothing is created, the push goes to the forgejo remote the
// server's answer gives, and the key is owner/name.
func TestHomeMoveAdoptsRemoteRepo(t *testing.T) {
	db := newDB(t)
	p := addProject(t, db, "Lead Engine", "private")
	f := newFakeExec(t, "main\nfeature\nbaton/T-1\n")
	f.remotes = map[string]string{"origin": "git@git.example.com:home/lead_engine.git"}
	srv := &fakeHome{info: adoptInfo()}
	m := &Mover{Cfg: testCfg, DB: db, Server: srv, Exec: f.run}

	pv, err := m.Preview(context.Background(), p)
	if err != nil || len(pv.Refusals) > 0 {
		t.Fatalf("preview %+v %v", pv, err)
	}
	if pv.Adopt == nil || pv.Adopt.Owner != "home" || pv.Repo != "lead_engine" || pv.Adopt.Remote != "origin" {
		t.Fatalf("preview adopts %+v repo %q, want home/lead_engine from origin", pv.Adopt, pv.Repo)
	}
	if out := pv.String(); !strings.Contains(out, "adopt existing repo home/lead_engine") || strings.Contains(out, "create baton/") {
		t.Errorf("preview text:\n%s", out)
	}

	_, res, err := m.Move(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Key != "home/lead_engine" || !slices.Equal(srv.owners, []string{"home"}) || !slices.Equal(srv.names, []string{"lead_engine"}) {
		t.Errorf("key %q, server asked owners %v names %v", res.Key, srv.owners, srv.names)
	}
	pushes := f.called("push")
	// An existing repo gets only its base branch, never the Mac's other branches.
	want := []string{"git", "push", "--atomic", "forgejo", "refs/heads/main:refs/heads/main"}
	if len(pushes) != 1 || !slices.Equal(pushes[0], want) {
		t.Errorf("pushes %v, want %v", pushes, want)
	}
	if out := pv.String(); !strings.Contains(out, "only the repo's default branch") || !strings.Contains(out, "stay local: baton/T-1, feature, main") {
		t.Errorf("preview does not list what is pushed and what stays:\n%s", out)
	}
	if !slices.ContainsFunc(f.called("remote"), func(c []string) bool {
		return slices.Equal(c, []string{"git", "remote", "add", "forgejo", "ssh://git@forgejo.test/home/lead_engine.git"})
	}) {
		t.Errorf("remote calls %v", f.called("remote"))
	}
	if h, _ := GetHome(db, p.ID); h.Home != HomeServer || h.ForgejoRepo != "home/lead_engine" {
		t.Errorf("home %+v", h)
	}
}

func TestHomeMoveAdoptionChoices(t *testing.T) {
	t.Run("--create ignores the remote and creates in the server's org", func(t *testing.T) {
		db := newDB(t)
		p := addProject(t, db, "gamma", "private")
		f := newFakeExec(t, "main\n")
		f.remotes = map[string]string{"origin": "git@git.example.com:home/gamma.git"}
		srv := &fakeHome{info: adoptInfo()}
		m := &Mover{Cfg: testCfg, DB: db, Server: srv, Exec: f.run}
		pv, res, err := m.Move(context.Background(), p, ForceCreate())
		if err != nil || pv.Adopt != nil || res.Key != "baton/gamma" || !slices.Equal(srv.owners, []string{""}) {
			t.Fatalf("pv %+v res %+v owners %v err %v", pv.Adopt, res, srv.owners, err)
		}
		if srv.infos != 1 { // only the host check of the URL the server sent for the new remote
			t.Errorf("--create asked the server for its info %d times, want 1 (the host check)", srv.infos)
		}
	})
	t.Run("a remote on another host or in another org creates as before", func(t *testing.T) {
		for _, url := range []string{"git@github.com:home/gamma.git", "git@git.example.com:ops/gamma.git", "/srv/mirror/gamma.git"} {
			db := newDB(t)
			p := addProject(t, db, "gamma", "private")
			f := newFakeExec(t, "main\n")
			f.remotes = map[string]string{"origin": url}
			srv := &fakeHome{info: adoptInfo()}
			pv, res, err := (&Mover{Cfg: testCfg, DB: db, Server: srv, Exec: f.run}).Move(context.Background(), p)
			if err != nil || pv.Adopt != nil || res.Key != "baton/gamma" {
				t.Errorf("%s: adopt %+v key %q err %v", url, pv.Adopt, res.Key, err)
			}
		}
	})
	t.Run("a server that cannot be asked refuses instead of creating a duplicate", func(t *testing.T) {
		db := newDB(t)
		p := addProject(t, db, "gamma", "private")
		f := newFakeExec(t, "main\n")
		f.remotes = map[string]string{"origin": "git@git.example.com:home/gamma.git"}
		srv := &fakeHome{infoErr: errors.New("connection refused")}
		_, _, err := (&Mover{Cfg: testCfg, DB: db, Server: srv, Exec: f.run}).Move(context.Background(), p)
		if !errors.Is(err, ErrMoveRefused) || !strings.Contains(err.Error(), "--create") {
			t.Fatalf("err = %v", err)
		}
		if srv.ensured != 0 || len(f.called("push")) != 0 {
			t.Error("acted despite the refusal")
		}
	})
	t.Run("an existing forgejo remote elsewhere keeps the refusal", func(t *testing.T) {
		db := newDB(t)
		p := addProject(t, db, "gamma", "private")
		f := newFakeExec(t, "main\n")
		f.remotes = map[string]string{"origin": "git@git.example.com:home/gamma.git"}
		f.remote = "ssh://elsewhere/gamma.git"
		srv := &fakeHome{info: adoptInfo()}
		if _, _, err := (&Mover{Cfg: testCfg, DB: db, Server: srv, Exec: f.run}).Move(context.Background(), p); err == nil || len(f.called("push")) != 0 {
			t.Fatalf("moved despite a foreign forgejo remote: %v", err)
		}
	})
	t.Run("a server answering another key stops before the push", func(t *testing.T) {
		db := newDB(t)
		p := addProject(t, db, "gamma", "private")
		f := newFakeExec(t, "main\n")
		f.remotes = map[string]string{"origin": "git@git.example.com:home/gamma.git"}
		m := &Mover{Cfg: testCfg, DB: db, Server: &wrongKey{fakeHome{info: adoptInfo()}}, Exec: f.run}
		if _, _, err := m.Move(context.Background(), p); err == nil || len(f.called("push")) != 0 {
			t.Fatalf("pushed after a mismatched key: %v", err)
		}
	})
}

type wrongKey struct{ fakeHome }

func (w *wrongKey) EnsureHome(ctx context.Context, _, name, id string) (HomeMoveResponse, error) {
	return w.fakeHome.EnsureHome(ctx, "", name, id) // answers baton/<name> for an adoption
}

// A push the repo rejects (it has commits the Mac lacks) fails the move,
// says so, and records no home.
func TestHomeMoveAdoptionRejectedPush(t *testing.T) {
	db := newDB(t)
	p := addProject(t, db, "gamma", "private")
	f := newFakeExec(t, "main\n")
	f.remotes = map[string]string{"origin": "git@git.example.com:home/gamma.git"}
	f.pushErr = errors.New("exit status 1")
	f.pushOut = "! [rejected] main -> main (non-fast-forward)"
	srv := &fakeHome{info: adoptInfo()}
	_, _, err := (&Mover{Cfg: testCfg, DB: db, Server: srv, Exec: f.run}).Move(context.Background(), p)
	if err == nil || !strings.Contains(err.Error(), "nothing moved") || !strings.Contains(err.Error(), "non-fast-forward") {
		t.Fatalf("err = %v", err)
	}
	if srv.cloned != 0 {
		t.Error("server cloned after a rejected push")
	}
	if h, _ := GetHome(db, p.ID); h.Home != HomeLocal {
		t.Errorf("home %+v", h)
	}
	for _, c := range f.called("push") {
		if slices.Contains(c, "--force") || slices.Contains(c, "-f") || !slices.Contains(c, "--atomic") {
			t.Errorf("push %v", c)
		}
	}
}

// --- server side ---

func TestHomeMoveOwnerOnServer(t *testing.T) {
	setup := func(t *testing.T) (*serverEnv, *fakeRepos) {
		e := newServerEnv(t)
		e.srv.Cfg.Server.ForgejoAdoptOwners = []string{"home", "Labs"}
		repos := &fakeRepos{}
		e.srv.Repos = repos
		return e, repos
	}
	t.Run("an owner that is not allow-listed is refused, nothing is looked up", func(t *testing.T) {
		e, repos := setup(t)
		for _, owner := range []string{"ops", "../x", "home/x", "ba", "https://evil/x", "-x"} {
			code, body := e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "gamma", LocalID: "gamma", Owner: owner})
			if code != http.StatusBadRequest {
				t.Errorf("owner %q: %d %s, want 400", owner, code, body)
			}
		}
		if len(repos.adopted) != 0 || len(repos.cloned) != 0 {
			t.Errorf("looked up %v cloned %v", repos.adopted, repos.cloned)
		}
		var n int
		_ = e.db.QueryRow(`SELECT COUNT(*) FROM home_moves`).Scan(&n)
		if n != 0 {
			t.Errorf("%d moves recorded", n)
		}
	})
	t.Run("an adopt owner is looked up, never created, and keys the move", func(t *testing.T) {
		e, repos := setup(t)
		code, body := e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "gamma", LocalID: "gamma", Owner: "LABS"})
		if code != http.StatusOK {
			t.Fatalf("move: %d %s", code, body)
		}
		var res HomeMoveResponse
		_ = json.Unmarshal(body, &res)
		if res.Key != "Labs/gamma" || res.CloneURL != "ssh://git@forgejo.test/Labs/gamma.git" {
			t.Errorf("response %+v", res)
		}
		if !slices.Equal(repos.adopted, []string{"Labs/gamma"}) {
			t.Errorf("adopt lookups %v", repos.adopted)
		}
		var dev string
		if err := e.db.QueryRow(`SELECT device FROM home_moves WHERE key = 'Labs/gamma'`).Scan(&dev); err != nil || dev != e.device {
			t.Errorf("home_moves: %q %v", dev, err)
		}
		// The clone accepts the issued spelling only, and clones under the adopt owner.
		if code, _ := e.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: "labs/gamma"}); code != http.StatusBadRequest {
			t.Errorf("clone with another spelling: %d", code)
		}
		if code, body := e.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: "Labs/gamma"}); code != http.StatusOK {
			t.Fatalf("clone: %d %s", code, body)
		}
		if !slices.Equal(repos.clonedKeys, []string{"Labs/gamma"}) {
			t.Errorf("cloned %v", repos.clonedKeys)
		}
		var home, repo string
		_ = e.db.QueryRow(`SELECT home, forgejo_repo FROM project_home WHERE project_id = 'srv-gamma'`).Scan(&home, &repo)
		if home != HomeServer || repo != "Labs/gamma" {
			t.Errorf("home %q %q", home, repo)
		}
		var pk string
		if err := e.db.QueryRow(`SELECT key FROM project_keys WHERE project_id = 'srv-gamma'`).Scan(&pk); err != nil || pk != "Labs/gamma" {
			t.Errorf("project_keys %q %v", pk, err)
		}
	})
	t.Run("owner and name are compared without case; Forgejo's spelling becomes the key", func(t *testing.T) {
		e, repos := setup(t)
		repos.canon = map[string]string{"home/gamma": "Gamma"}
		code, body := e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "gamma", LocalID: "gamma", Owner: "home"})
		var res HomeMoveResponse
		_ = json.Unmarshal(body, &res)
		if code != http.StatusOK || res.Key != "home/Gamma" {
			t.Fatalf("move: %d %s", code, body)
		}
		if code, body := e.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: "home/Gamma"}); code != http.StatusOK {
			t.Fatalf("clone: %d %s", code, body)
		}
		// The same repo asked for again in other spellings is already on the server.
		for _, name := range []string{"gamma", "GAMMA", "Gamma"} {
			if code, body := e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: name, LocalID: "other", Owner: "HOME"}); code != http.StatusConflict {
				t.Errorf("move %q again: %d %s, want 409", name, code, body)
			}
		}
		if code, _ := e.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: "home/GAMMA"}); code == http.StatusInternalServerError {
			t.Errorf("clone with another case crashed")
		}
	})
	t.Run("an adoption the checks refuse says why and records nothing", func(t *testing.T) {
		e, repos := setup(t)
		repos.adoptErr = errors.New("forgejo: home/gamma is archived; unarchive it in Forgejo first")
		code, body := e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "gamma", LocalID: "gamma", Owner: "home"})
		if code != http.StatusUnprocessableEntity || !strings.Contains(string(body), "archived") {
			t.Fatalf("move: %d %s", code, body)
		}
		var n int
		_ = e.db.QueryRow(`SELECT COUNT(*) FROM home_moves`).Scan(&n)
		if n != 0 {
			t.Errorf("%d moves recorded", n)
		}
	})
	t.Run("an empty or the create owner stays the create path", func(t *testing.T) {
		e, repos := setup(t)
		for _, owner := range []string{"", "baton", "Baton"} {
			name := "g" + strings.ToLower(owner)
			code, body := e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: name, LocalID: name, Owner: owner})
			if code != http.StatusOK || !strings.Contains(string(body), `"key":"baton/`+name+`"`) {
				t.Errorf("owner %q: %d %s", owner, code, body)
			}
		}
		if len(repos.adopted) != 0 {
			t.Errorf("adopt lookups %v", repos.adopted)
		}
	})
	t.Run("with no adopt owners configured the feature is off", func(t *testing.T) {
		e := newServerEnv(t)
		e.srv.Repos = &fakeRepos{}
		if code, _ := e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "gamma", LocalID: "gamma", Owner: "home"}); code != http.StatusBadRequest {
			t.Errorf("code %d, want 400", code)
		}
	})
	t.Run("home info lists hosts and owners and needs a device token", func(t *testing.T) {
		e, _ := setup(t)
		e.srv.ForgejoHosts = func() []string { return []string{"git.example.com"} }
		code, body := e.do(t, http.MethodGet, "/api/sat/home/info", nil)
		var info HomeInfo
		if err := json.Unmarshal(body, &info); err != nil || code != http.StatusOK {
			t.Fatalf("info: %d %s %v", code, body, err)
		}
		if !slices.Equal(info.Hosts, []string{"git.example.com"}) || info.Owner != "baton" || !slices.Equal(info.AdoptOwners, []string{"home", "Labs"}) {
			t.Errorf("info %+v", info)
		}
		if code, _ := doReq(t, e.ts.URL, "", http.MethodGet, "/api/sat/home/info", nil); code != http.StatusUnauthorized {
			t.Errorf("without a token: %d", code)
		}
	})
}

// The Mac follows a server-side rekey: the poll carries the new key and URL,
// the Mac re-points its forgejo remote and stores the key. Without a new URL
// (or on the first poll) it leaves the remote alone.
func TestPollFollowsRekey(t *testing.T) {
	e := newServerEnv(t)
	e.srv.ForgejoHosts = func() []string { return []string{"forgejo.test"} }
	db := newDB(t)
	p := addProject(t, db, "gamma", "private")
	if err := setHome(db, p.ID, HomeServer, "baton/gamma"); err != nil {
		t.Fatal(err)
	}
	f := newFakeExec(t, "main\n")
	f.remote = "ssh://git@forgejo.test/baton/gamma.git"
	c := newClient(t, db, e.ts.URL, e.token)
	c.Exec = f.run
	const newURL = "ssh://git@forgejo.test/home/gamma.git"
	follow := func(c *Client, h Home) error { return c.followRekey(context.Background(), h) }

	// Same key: nothing to do.
	if err := follow(c, Home{Key: "baton/gamma", LocalID: p.ID, Home: HomeServer, CloneURL: newURL}); err != nil || len(f.called("remote")) != 0 {
		t.Fatalf("same key: %v %v", err, f.calls)
	}
	// No URL from an older server: the key changes, the remote stays.
	if err := follow(c, Home{Key: "home/gamma", LocalID: p.ID, Home: HomeServer}); err != nil || len(f.called("remote")) != 0 {
		t.Fatalf("no url: %v %v", err, f.calls)
	}
	// A hostile URL, or one on a host that is not the server's Forgejo, is
	// refused and the stored key is kept for a retry.
	for _, bad := range []string{"ext::sh -c id", "--upload-pack=x", "ssh://git:pw@forgejo.test/x.git", "https://forgejo.test/x.git", "a b",
		"ssh://git@evil.example/home/gamma.git", "git@evil.example:home/gamma.git", "ssh://git@forgejo.test.evil.example/home/gamma.git"} {
		if err := follow(c, Home{Key: "home/gamma", LocalID: p.ID, Home: HomeServer, CloneURL: bad}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if len(f.called("remote")) != 0 {
		t.Fatalf("a refused URL reached git: %v", f.called("remote"))
	}
	if err := follow(c, Home{Key: "home/gamma", LocalID: p.ID, Home: HomeServer, CloneURL: newURL}); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(f.called("remote"), func(a []string) bool {
		return slices.Equal(a, []string{"git", "remote", "set-url", "forgejo", newURL})
	}) {
		t.Errorf("remote calls %v", f.called("remote"))
	}
	// A project without a forgejo remote on this Mac ("No such remote") is left alone, not an error.
	f2 := newFakeExec(t, "main\n")
	c2 := newClient(t, db, e.ts.URL, e.token)
	c2.Exec = f2.run
	if err := follow(c2, Home{Key: "other/gamma", LocalID: p.ID, Home: HomeServer, CloneURL: newURL}); err != nil {
		t.Errorf("no remote: %v", err)
	}
	if len(f2.called("remote")) != 1 { // only the get-url probe
		t.Errorf("calls %v", f2.calls)
	}
	// Any other get-url failure (git error, directory gone) is an error: the key is not stored.
	c3 := newClient(t, db, e.ts.URL, e.token)
	c3.Exec = func(context.Context, string, string, ...string) ([]byte, error) {
		return []byte("fatal: cannot change to '/gone': No such file or directory"), errors.New("exit status 128")
	}
	if err := follow(c3, Home{Key: "other/gamma", LocalID: p.ID, Home: HomeServer, CloneURL: newURL}); err == nil {
		t.Error("a git failure counted as a missing remote")
	}
	// The server cannot be asked for its hosts: refused too.
	c4 := newClient(t, db, "http://127.0.0.1:1", e.token)
	c4.Exec = f.run
	if err := follow(c4, Home{Key: "other/gamma", LocalID: p.ID, Home: HomeServer, CloneURL: newURL}); err == nil {
		t.Error("re-pointed without the server's host list")
	}
}

// One home whose remote cannot be re-pointed does not stop the poll: the
// other homes are applied, a pending command still runs, and the bad home keeps
// its old key so the next poll retries it.
func TestPollBadHomeDoesNotBlockCommands(t *testing.T) {
	e := newServerEnv(t)
	e.srv.ForgejoHosts = func() []string { return []string{"forgejo.test"} }
	mac := newDB(t)
	bad := addProject(t, mac, "badproj", "private")
	good := addProject(t, mac, "goodproj", "private")
	other := addProject(t, mac, "macproj", "private") // stays Mac-homed: the command is for it
	for _, h := range []struct {
		p    projects.Project
		key  string
		repo string
		url  string
	}{
		{bad, "home/badproj", "baton/badproj", "ssh://git@evil.example/home/badproj.git"},
		{good, "home/goodproj", "baton/goodproj", "ssh://git@forgejo.test/home/goodproj.git"},
	} {
		if _, err := e.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, ?, ?)`, h.key, e.device, h.p.ID, "srv-"+h.p.Name); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.Exec(`INSERT INTO project_home (project_id, home, forgejo_repo, clone_url) VALUES (?, 'server', ?, ?)`, "srv-"+h.p.Name, h.key, h.url); err != nil {
			t.Fatal(err)
		}
		if err := setHome(mac, h.p.ID, HomeServer, h.repo); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, ?, 'srv-mac')`, e.device+"/"+other.ID, e.device, other.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.CreateCommand(e.device, e.device+"/"+other.ID, CmdDecide, map[string]string{"item": "D-1", "answer": "a"}); err != nil {
		t.Fatal(err)
	}
	f := newFakeExec(t, "main\n")
	f.remote = "ssh://git@forgejo.test/baton/x.git"
	c := newClient(t, mac, e.ts.URL, e.token)
	c.Exec = f.run
	c.Now = func() time.Time { return e.now } // the command was queued on the server's (fixed) clock
	applied := 0
	c.Apply = func(Command) (string, error) { applied++; return "done", nil }
	err := c.Poll(context.Background())
	if err == nil || !strings.Contains(err.Error(), "home/badproj") {
		t.Fatalf("poll error = %v, want the bad home reported", err)
	}
	if applied != 1 {
		t.Errorf("the pending command ran %d times, want 1", applied)
	}
	if h, _ := GetHome(mac, bad.ID); h.ForgejoRepo != "baton/badproj" {
		t.Errorf("bad home key %q, want the old key kept", h.ForgejoRepo)
	}
	if h, _ := GetHome(mac, good.ID); h.ForgejoRepo != "home/goodproj" {
		t.Errorf("good home key %q, want home/goodproj", h.ForgejoRepo)
	}
}

// End to end over HTTP: a rekeyed project reaches the Mac through the poll.
func TestPollCarriesRekeyedHome(t *testing.T) {
	e := newServerEnv(t)
	e.srv.ForgejoHosts = func() []string { return []string{"forgejo.test"} }
	mac := newDB(t)
	p := addProject(t, mac, "gamma", "private")
	if _, err := e.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES ('home/gamma', ?, ?, 'srv-1')`, e.device, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`INSERT INTO project_home (project_id, home, forgejo_repo, clone_url) VALUES ('srv-1', 'server', 'home/gamma', 'ssh://git@forgejo.test/home/gamma.git')`); err != nil {
		t.Fatal(err)
	}
	if err := setHome(mac, p.ID, HomeServer, "baton/gamma"); err != nil {
		t.Fatal(err)
	}
	f := newFakeExec(t, "main\n")
	f.remote = "ssh://git@forgejo.test/baton/gamma.git"
	c := newClient(t, mac, e.ts.URL, e.token)
	c.Exec = f.run
	if err := c.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h, _ := GetHome(mac, p.ID); h.ForgejoRepo != "home/gamma" {
		t.Errorf("mac key %q", h.ForgejoRepo)
	}
	if !slices.ContainsFunc(f.called("remote"), func(a []string) bool {
		return slices.Equal(a, []string{"git", "remote", "set-url", "forgejo", "ssh://git@forgejo.test/home/gamma.git"})
	}) {
		t.Errorf("remote calls %v", f.called("remote"))
	}
}
