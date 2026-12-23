package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"baton/internal/actions"
	"baton/internal/auth"
	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/dispatch"
	"baton/internal/mcpserver"
	"baton/internal/projects"
	"baton/internal/satellite"
	"baton/internal/state"
)

const (
	e2eHost     = "baton.example.com"
	e2eTeam     = "team"
	e2eAud      = "aud-e2e"
	e2eEmail    = "owner@example.com"
	e2eClientID = "cid.access"
	e2eSecret   = "csecret-e2e"
	e2eToken    = "forgejo-api-token-e2e"
)

// fakeAccess plays Cloudflare: it holds the signing key, serves the JWKS
// and turns a request into what the tunnel delivers (a signed assertion
// for the owner's browser or for the satellite's service token).
type fakeAccess struct {
	key *rsa.PrivateKey
	now func() time.Time
}

func (a *fakeAccess) jwks() []byte {
	pub := a.key.PublicKey
	b, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "RSA", "kid": "k1", "alg": "RS256", "use": "sig",
		"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}}})
	return b
}

func (a *fakeAccess) sign(t *testing.T, claims map[string]any) string {
	t.Helper()
	now := a.now().Unix()
	claims["aud"] = []string{e2eAud}
	claims["iss"] = "https://" + e2eTeam + ".cloudflareaccess.com"
	claims["iat"], claims["nbf"], claims["exp"] = now, now-5, now+600
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	c, _ := json.Marshal(claims)
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// edge wraps the server's handler like Cloudflare Access plus the tunnel:
// a valid service token becomes a service assertion, X-Test-Email an email
// assertion (the browser after Access login); anything else is sent to the
// Access login page. The request reaches Baton with the public host.
func (a *fakeAccess) edge(t *testing.T, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(auth.AccessHeader)
		switch {
		case r.Header.Get("CF-Access-Client-Id") == e2eClientID && r.Header.Get("CF-Access-Client-Secret") == e2eSecret:
			r.Header.Set(auth.AccessHeader, a.sign(t, map[string]any{"common_name": e2eClientID, "type": "app"}))
		case r.Header.Get("X-Test-Email") != "":
			r.Header.Set(auth.AccessHeader, a.sign(t, map[string]any{"email": r.Header.Get("X-Test-Email"), "type": "app"}))
		default:
			http.Redirect(w, r, "https://"+e2eTeam+".cloudflareaccess.com/cdn-cgi/access/login", http.StatusFound)
			return
		}
		r.Header.Del("CF-Access-Client-Id")
		r.Header.Del("CF-Access-Client-Secret")
		r.Header.Del("X-Test-Email")
		r.Host = e2eHost
		next.ServeHTTP(w, r)
	})
}

// routeJWKS answers the team's certs URL in-process and sends every other
// request (Forgejo API, the server) over the network.
type routeJWKS struct{ a *fakeAccess }

func (rt routeJWKS) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == e2eTeam+".cloudflareaccess.com" && r.URL.Path == "/cdn-cgi/access/certs" {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.Write(rt.a.jwks())
		return rec.Result(), nil
	}
	if strings.HasSuffix(r.URL.Host, "cloudflareaccess.com") || strings.HasSuffix(r.URL.Host, "telegram.org") {
		return nil, io.ErrUnexpectedEOF // never reach the real services
	}
	return http.DefaultTransport.RoundTrip(r)
}

// fakeForgejoHost is the host of the fake Forgejo's ssh_url (the host of its
// API url too, so the server counts it as one of its Forgejo hosts). git reaches
// it through fakeSSH, which runs the remote command on the bare repos' directory
// instead of connecting: the SSH transport stays git's business, not Baton's.
const fakeForgejoHost = "127.0.0.1"

// fakeSSH puts an `ssh` stand-in first on PATH (git runs `ssh ...` from
// gitsync.SSHCommand): it takes the remote command git sends
// (`git-upload-pack '/baton/x.git'`) and runs it with the repo path under root.
func fakeSSH(t *testing.T, dir, root string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "fakebin"), 0o700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "fakebin", "ssh")
	body := "#!/bin/sh\nfor last; do :; done\nexec sh -c \"$(printf '%s' \"$last\" | sed \"s#'/#'" + root + "/#\")\"\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(dir, "fakebin")+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// fakeForgejo is the Forgejo API over temp bare repos.
type fakeForgejo struct {
	t    *testing.T
	root string
	mu   sync.Mutex
	auth []string
	// adopted are the existing repos of other orgs (T-49): "owner/name" -> how Forgejo describes them.
	adopted map[string]fakeAdopted
	// pulls answers the pull request API (T-77); nil = not served.
	pulls http.HandlerFunc
}

// fakeAdopted describes an existing repo of an adopt org; its bare repo lives under root/<owner>/<name>.git.
type fakeAdopted struct {
	Default                         string
	ReadOnly, Archived, BotCantPush bool
	Protected                       bool
}

func (f *fakeForgejo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.pulls != nil && (strings.Contains(r.URL.Path, "/pulls") || r.URL.Path == "/api/v1/user") {
		f.pulls(w, r)
		return
	}
	f.mu.Lock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.mu.Unlock()
	if r.Header.Get("Authorization") != "token "+e2eToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	repo := func(owner, name string) map[string]string {
		return map[string]string{"ssh_url": "ssh://git@" + fakeForgejoHost + "/" + owner + "/" + name + ".git",
			"clone_url": "https://git.example.invalid/" + owner + "/" + name + ".git"}
	}
	if f.serveAdopted(w, r) {
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/orgs/baton/repos":
		var body struct{ Name string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		dir := filepath.Join(f.root, "baton", body.Name+".git")
		if _, err := os.Stat(dir); err == nil {
			w.WriteHeader(http.StatusConflict)
			return
		}
		if out, err := exec.Command("git", "init", "-q", "--bare", "-b", "main", dir).CombinedOutput(); err != nil {
			f.t.Errorf("forgejo init: %v %s", err, out)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(repo("baton", body.Name))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/repos/baton/"):
		name := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/baton/")
		if _, err := os.Stat(filepath.Join(f.root, "baton", name+".git")); err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(repo("baton", name))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// serveAdopted answers the read-only repo, branch and file endpoints of the adopted repos.
func (f *fakeForgejo) serveAdopted(w http.ResponseWriter, r *http.Request) bool {
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/v1/repos/")
	if !ok || r.Method != http.MethodGet {
		return false
	}
	seg := strings.SplitN(rest, "/", 3)
	if len(seg) < 2 {
		return false
	}
	// Forgejo finds a repo whatever the letter case and answers with its own spelling.
	var key string
	var a fakeAdopted
	f.mu.Lock()
	for k, v := range f.adopted {
		if strings.EqualFold(k, seg[0]+"/"+seg[1]) {
			key, a = k, v
		}
	}
	f.mu.Unlock()
	if key == "" {
		return false
	}
	owner, name, _ := strings.Cut(key, "/")
	seg[0], seg[1] = owner, name
	bare := filepath.Join(f.root, owner, name+".git")
	has := func(args ...string) bool {
		return exec.Command("git", append([]string{"-C", bare}, args...)...).Run() == nil
	}
	switch {
	case len(seg) == 2:
		_ = json.NewEncoder(w).Encode(map[string]any{"name": seg[1], "default_branch": a.Default, "archived": a.Archived, "empty": false,
			"ssh_url":     "ssh://git@" + fakeForgejoHost + "/" + key + ".git",
			"permissions": map[string]bool{"push": !a.ReadOnly, "admin": false, "pull": true}})
	case strings.HasPrefix(seg[2], "branches/"):
		b := strings.TrimPrefix(seg[2], "branches/")
		if !has("rev-parse", "--verify", "--quiet", "refs/heads/"+b) {
			w.WriteHeader(http.StatusNotFound)
			return true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": b, "protected": a.Protected, "user_can_push": !a.BotCantPush})
	case strings.HasPrefix(seg[2], "contents/"):
		if !has("cat-file", "-e", r.URL.Query().Get("ref")+":"+strings.TrimPrefix(seg[2], "contents/")) {
			w.WriteHeader(http.StatusNotFound)
			return true
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "file"})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
	return true
}

// fakeAgent commits one file in the run's worktree, like an agent would.
type fakeAgent struct{ t *testing.T }

func (a fakeAgent) Run(_ context.Context, s dispatch.RunSpec) dispatch.RunResult {
	if s.OnStart != nil {
		s.OnStart(os.Getpid())
	}
	if err := os.WriteFile(filepath.Join(s.Worktree, "thing.go"), []byte("package thing\n"), 0o644); err != nil {
		return dispatch.RunResult{Err: err}
	}
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", "Add the thing"}} {
		cmd := exec.Command("git", append([]string{"-C", s.Worktree}, args...)...)
		cmd.Env = s.Env
		if out, err := cmd.CombinedOutput(); err != nil {
			a.t.Errorf("agent git %v: %v %s", args, err, out)
			return dispatch.RunResult{Err: err}
		}
	}
	return dispatch.RunResult{USD: 0.75, Summary: "Added the thing."}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v %s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeRepo(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "init", "-q", "-b", "main")
	md := "# Backlog\n\n## Needs decision\n\n## Ready\n\n## In progress\n\n## In review\n\n## Blocked\n\n## Done\n"
	for f, body := range map[string]string{"BACKLOG.md": md, "README.md": "# " + name + "\n"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "init")
}

func openTestEnv(t *testing.T, cfg config.Config) *env {
	t.Helper()
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := state.Open(cfg.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &env{cfg: cfg, db: db}
}

// e2e is a server Baton behind a fake Cloudflare edge and a satellite
// Baton talking to it, with a temp Forgejo.
type e2e struct {
	t        *testing.T
	ctx      context.Context
	root     string
	access   *fakeAccess
	forgejo  *fakeForgejo
	srv, mac *serve
	srvEnv   *env
	macEnv   *env
	edge     *httptest.Server
	cookie   string
	gamma    projects.Project // the Mac's private project, moved to the server
	srvGamma projects.Project // its server clone
	shop     projects.Project // the Mac's work project, uploads off
	// agentHome is the runner's home (newE2EWith remote).
	agentHome string
	// sent records what the server's notifier was asked to send.
	sent *sentLog
}

func newE2E(t *testing.T) *e2e { return newE2EWith(t, false) }

// newE2EWith: remote runs the server role's agents through a `baton runner`
// on a temp socket (in process, accepting this test's own uid as Baton's)
// with a fake claude script, instead of the in-process fake agent.
func newE2EWith(t *testing.T, remote bool) *e2e {
	t.Helper()
	root := t.TempDir()
	gitconfig := filepath.Join(root, "gitconfig") // a global identity for Baton's own commits
	if err := os.WriteFile(gitconfig, []byte("[user]\n\tname = Test\n\temail = test@example.invalid\n[maintenance]\n\tauto = false\n[gc]\n\tauto = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"HOME": filepath.Join(root, "home"), "GIT_CONFIG_GLOBAL": gitconfig, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "Test", "GIT_AUTHOR_EMAIL": "test@example.invalid",
		"GIT_COMMITTER_NAME": "Test", "GIT_COMMITTER_EMAIL": "test@example.invalid", "CREDENTIALS_DIRECTORY": "",
	} {
		t.Setenv(k, v)
	}
	fakeSSH(t, root, filepath.Join(root, "forgejo"))
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	x := &e2e{t: t, ctx: ctx, root: root, access: &fakeAccess{key: key, now: time.Now}}
	x.forgejo = &fakeForgejo{t: t, root: filepath.Join(root, "forgejo")}
	fg := httptest.NewServer(x.forgejo)
	t.Cleanup(fg.Close)
	hc := &http.Client{Transport: routeJWKS{a: x.access}, Timeout: 30 * time.Second}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	check := func(context.Context, string) (bool, string) { return true, "ok   go test" }
	runner := func(string) dispatch.Runner { return fakeAgent{t: t} }

	// The server (the VM).
	sc := config.Default()
	sc.WorkProfileName, sc.RestrictedTerms = "yonder", []string{"yonder"} // the owner's setup
	sc.Role = config.RoleServer
	// The host check reads the real disk and memory of the machine the tests run on.
	sc.Dispatch.MinFreeDiskPercent, sc.Dispatch.MinMemAvailableMB = 0, 0
	sc.Git = config.GitCfg{Name: "Baton Test", Email: "baton@example.invalid"}
	sc.Egress.Listen = "127.0.0.1:0"     // the egress proxy of the remote variant: a port of its own
	sc.AgentTools.Listen = "127.0.0.1:0" // and so for the agent tools
	sc.DataDir = filepath.Join(root, "srv", "data")
	sc.VaultPath = filepath.Join(root, "srv", "vault")
	if err := os.MkdirAll(sc.VaultPath, 0o755); err != nil { // a real install has its vault folder
		t.Fatal(err)
	}
	sc.BatonRepo, sc.BatonRepoSet = filepath.Join(root, "srv", "none"), true
	sc.Roots = []config.Root{{Path: filepath.Join(root, "srv", "repos"), Profile: "private"}}
	sc.Server = config.ServerCfg{PublicHost: e2eHost, AccessTeam: e2eTeam + ".cloudflareaccess.com", AccessAud: e2eAud,
		AllowedEmail: e2eEmail, AccessServiceClientID: e2eClientID, ReposDir: filepath.Join(root, "srv", "repos"),
		WorktreesDir: filepath.Join(root, "srv", "worktrees"), ForgejoURL: fg.URL, ForgejoOwner: "baton",
		ForgejoAdoptOwners: []string{"exampleorg", "labs"}, CredentialsDir: filepath.Join(root, "srv", "creds")}
	if err := config.Validate(sc); err != nil {
		t.Fatal(err)
	}
	srvCreds := credentials.NewMemory()
	if err := srvCreds.Set("forgejo-token", e2eToken); err != nil {
		t.Fatal(err)
	}
	srvDeps := serveDeps{Creds: srvCreds, Runner: runner, Check: check, HTTP: hc}
	if remote {
		sc.Server.AgentHome = filepath.Join(root, "agent")
		x.agentHome = sc.Server.AgentHome
		sc.Server.RunnerSocket = startTestRunner(t, ctx, sc, filepath.Join(root, "bin"))
		if err := srvCreds.Set("claude-token", e2eClaudeToken); err != nil {
			t.Fatal(err)
		}
		srvDeps = serveDeps{Creds: srvCreds, HTTP: hc} // the real wiring: runner client from the config
	}
	x.srvEnv = openTestEnv(t, sc)
	sent := &sentLog{}
	x.sent = sent
	srvDeps.Notify = sent
	x.srv, err = buildServe(ctx, x.srvEnv, log, 7420, srvDeps)
	if err != nil {
		t.Fatal(err)
	}
	x.edge = httptest.NewServer(x.access.edge(t, x.srv.handler))
	t.Cleanup(x.edge.Close)
	if x.cookie, err = x.srv.auth.NewSession("e2e browser"); err != nil {
		t.Fatal(err)
	}

	// The Mac (satellite) with a private and a work project.
	macHome := filepath.Join(root, "mac")
	writeRepo(t, filepath.Join(macHome, "code", "private", "gamma"), "gamma")
	writeRepo(t, filepath.Join(macHome, "code", "work", "shop"), "shop")
	mc := config.Default()
	mc.WorkProfileName, mc.RestrictedTerms = "yonder", []string{"yonder"} // the owner's setup
	mc.Role = config.RoleSatellite
	mc.DataDir = filepath.Join(macHome, "data")
	mc.VaultPath = filepath.Join(macHome, "vault")
	if err := os.MkdirAll(mc.VaultPath, 0o755); err != nil {
		t.Fatal(err)
	}
	mc.BatonRepo, mc.BatonRepoSet = filepath.Join(macHome, "none"), true
	mc.Roots = []config.Root{{Path: filepath.Join(macHome, "code", "work"), Profile: "yonder"}, {Path: filepath.Join(macHome, "code", "private"), Profile: "private"}}
	mc.Satellite = config.SatelliteCfg{ServerURL: x.edge.URL, Device: "mac"}
	if err := config.Validate(mc); err != nil {
		t.Fatal(err)
	}
	_, token, err := x.srv.sat.PairDevice("mac") // `baton satellite pair mac` on the server
	if err != nil {
		t.Fatal(err)
	}
	macCreds := credentials.NewMemory()
	for k, v := range map[string]string{satellite.CredDeviceToken: token, satellite.CredAccessClientID: e2eClientID, satellite.CredAccessSecret: e2eSecret} {
		if err := macCreds.Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	x.macEnv = openTestEnv(t, mc)
	x.mac, err = buildServe(ctx, x.macEnv, log, 7420, serveDeps{Creds: macCreds, Runner: runner, Check: check, HTTP: hc, Notify: sent})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gamma", "shop"} {
		p, err := projects.Get(x.macEnv.db, name)
		if err != nil {
			t.Fatalf("the satellite's scan did not register %s: %v", name, err)
		}
		if err := projects.SetTrack(x.macEnv.db, p.ID, projects.TrackTracked); err != nil {
			t.Fatal(err)
		}
	}
	x.gamma, _ = projects.Get(x.macEnv.db, "gamma")
	x.shop, _ = projects.Get(x.macEnv.db, "shop")
	return x
}

// sentLog records notifications instead of osascript or Telegram.
type sentLog struct {
	mu   sync.Mutex
	msgs []string
}

func (s *sentLog) Send(title, body string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, title+": "+body)
	return nil
}

func (s *sentLog) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.msgs...)
}

// browser sends the owner's request: Access email identity plus his session.
func (x *e2e) browser(method, path, body string) (int, string) {
	x.t.Helper()
	req, err := http.NewRequest(method, x.edge.URL+path, strings.NewReader(body))
	if err != nil {
		x.t.Fatal(err)
	}
	req.Header.Set("X-Test-Email", e2eEmail)
	req.Header.Set("Cookie", auth.SessionCookieName+"="+x.cookie)
	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://"+e2eHost)
	}
	return x.send(req)
}

// device sends a request as the satellite: service token plus device token.
func (x *e2e) device(method, path, body string) (int, string) {
	x.t.Helper()
	req, err := http.NewRequest(method, x.edge.URL+path, strings.NewReader(body))
	if err != nil {
		x.t.Fatal(err)
	}
	tok, _ := x.mac.client.Creds.Get(satellite.CredDeviceToken)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("CF-Access-Client-Id", e2eClientID)
	req.Header.Set("CF-Access-Client-Secret", e2eSecret)
	req.Header.Set("Content-Type", "application/json")
	return x.send(req)
}

func (x *e2e) send(req *http.Request) (int, string) {
	x.t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		x.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// moveHome runs `baton home move gamma --yes` on the Mac (gitleaks faked).
func (x *e2e) moveHome() {
	x.t.Helper()
	m := &satellite.Mover{Cfg: config.Config{WorkProfileName: "work"}, DB: x.macEnv.db, Server: x.mac.client, Exec: func(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
		if name == "gitleaks" {
			return nil, nil // clean history
		}
		return satellite.DefaultExec(ctx, dir, name, args...)
	}}
	pv, res, err := m.Move(x.ctx, x.gamma)
	if err != nil {
		x.t.Fatalf("home move: %v\n%s", err, pv)
	}
	if x.srvGamma, err = projects.Get(x.srvEnv.db, res.ProjectID); err != nil {
		x.t.Fatal(err)
	}
}

// macMCP is a Claude session on the Mac in gamma's directory.
func (x *e2e) macMCP() *mcp.ClientSession {
	x.t.Helper()
	srv := mcpserver.New(mcpserver.Options{DB: x.macEnv.db, Config: x.macEnv.cfg, Cwd: x.gamma.Path, Version: "test",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Remote: x.mac.client})
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(x.ctx, st, nil)
	if err != nil {
		x.t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "v0"}, nil).Connect(x.ctx, ct, nil)
	if err != nil {
		x.t.Fatal(err)
	}
	x.t.Cleanup(func() { _ = cs.Close(); _ = ss.Wait() })
	return cs
}

func callMCP(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func itemIn(t *testing.T, p projects.Project, title string) backlog.Item {
	t.Helper()
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range doc.Items() {
		if it.Title == title {
			return *it
		}
	}
	t.Fatalf("%s has no item %q", p.Name, title)
	return backlog.Item{}
}

func (x *e2e) bare() string { return filepath.Join(x.forgejo.root, "baton", "gamma.git") }

// TestE2EServerAndSatellite runs the stage-3 flow across two in-process
// Batons: pair, home move, an item added from the Mac over the MCP proxy,
// a run the owner starts from his browser session that lands In review with
// its branch on Forgejo, Merge pushing main, the Mac pulling the merge, and
// a work project with uploads off showing up on the server as totals only.
func TestE2EServerAndSatellite(t *testing.T) {
	x := newE2E(t)

	// The satellite's first push registers it; the health strip shows it.
	if err := x.mac.client.Push(x.ctx); err != nil {
		t.Fatalf("first push: %v", err)
	}
	if code, body := x.browser("GET", "/api/system", ""); code != 200 || !strings.Contains(body, `"satellites":[{"last_seen":"`) || !strings.Contains(body, `"name":"mac"`) {
		t.Fatalf("system: %d %s", code, body)
	}

	// 1-2. Pair (in newE2E) and move gamma's home to the server.
	x.moveHome()
	if h, _ := satellite.GetHome(x.macEnv.db, x.gamma.ID); h.Home != satellite.HomeServer || h.ForgejoRepo != "baton/gamma" {
		t.Fatalf("mac home = %+v", h)
	}
	if x.srvGamma.Path != filepath.Join(x.srvEnv.cfg.Server.ReposDir, "gamma") || gitIn(t, x.srvGamma.Path, "remote", "get-url", "forgejo") != "ssh://git@"+fakeForgejoHost+"/baton/gamma.git" {
		t.Fatalf("server clone = %+v", x.srvGamma)
	}
	if code, body := x.browser("GET", "/api/projects/"+x.srvGamma.ID, ""); code != 200 || !strings.Contains(body, `"home":"server"`) {
		t.Fatalf("server project detail: %d %s", code, body)
	}

	// 3. Claude on the Mac adds an item; the server writes it.
	cs := x.macMCP()
	if text, isErr := callMCP(t, cs, "backlog_add", map[string]any{"title": "Add the thing", "size": "s"}); isErr {
		t.Fatalf("backlog_add over the proxy: %s", text)
	}
	it := itemIn(t, x.srvGamma, "Add the thing")
	if strings.Contains(gitIn(t, x.gamma.Path, "status", "--porcelain"), "BACKLOG.md") {
		t.Fatal("the Mac wrote its own BACKLOG.md for a server-homed project")
	}
	// The BACKLOG.md watcher hands the change to the Bookkeeper, which
	// commits and pushes it (flushed now instead of after 2 quiet minutes).
	x.srv.onBacklog(x.srvGamma)
	if err := x.srv.book.Flush(x.ctx, x.srvGamma); err != nil {
		t.Fatal(err)
	}
	if msg := gitIn(t, x.bare(), "log", "-1", "--format=%s", "main"); !strings.HasPrefix(msg, "backlog: ") {
		t.Fatalf("bookkeeping commit on forgejo/main = %q", msg)
	}

	// 4. The owner's browser session runs it on the VM.
	if code, body := x.browser("POST", "/api/runs/"+x.srvGamma.ID+"/"+it.ID, "{}"); code != 200 {
		t.Fatalf("run now: %d %s", code, body)
	}
	x.srv.d.Wait()

	// 5. In review, agent branch on Forgejo, worktree under worktrees_dir.
	run, err := dispatch.GetRun(x.srvEnv.db, x.srvGamma.ID, it.ID)
	if err != nil || run.State != dispatch.StateReview || itemIn(t, x.srvGamma, "Add the thing").Status != backlog.InReview {
		t.Fatalf("run = %+v %v", run, err)
	}
	if !strings.HasPrefix(run.Worktree, x.srvEnv.cfg.Server.WorktreesDir) {
		t.Fatalf("worktree %s outside worktrees_dir", run.Worktree)
	}
	if got := gitIn(t, x.bare(), "branch", "--list", run.Branch); !strings.Contains(got, run.Branch) {
		t.Fatalf("agent branch %s not on forgejo: %q", run.Branch, gitIn(t, x.bare(), "branch", "-a"))
	}

	// 6. Merge pushes main.
	if code, body := x.browser("POST", "/api/reviews/"+x.srvGamma.ID+"/"+it.ID+"/merge", "{}"); code != 200 {
		t.Fatalf("merge: %d %s", code, body)
	}
	if srvMain, fgMain := gitIn(t, x.srvGamma.Path, "rev-parse", "main"), gitIn(t, x.bare(), "rev-parse", "main"); srvMain != fgMain {
		t.Fatalf("forgejo main %s, server main %s", fgMain, srvMain)
	}
	if msg := gitIn(t, x.bare(), "log", "-1", "--format=%s", "main"); !strings.HasPrefix(msg, "Merge "+it.ID) {
		t.Fatalf("forgejo main tip = %q", msg)
	}

	// 7. The Mac pulls the merge commit, with the item Done.
	gitIn(t, x.gamma.Path, "pull", "-q", "--ff-only", "forgejo", "main")
	if msg := gitIn(t, x.gamma.Path, "log", "-1", "--format=%s"); !strings.HasPrefix(msg, "Merge "+it.ID) {
		t.Fatalf("mac main tip after pull = %q", msg)
	}
	if st := itemIn(t, x.gamma, "Add the thing").Status; st != backlog.Done {
		t.Fatalf("mac backlog after pull: %v", st)
	}
	if _, err := os.Stat(filepath.Join(x.gamma.Path, "thing.go")); err != nil {
		t.Fatal("the agent's file did not reach the Mac")
	}
	for _, a := range x.forgejo.auth {
		if a != "token "+e2eToken {
			t.Fatalf("a Forgejo API call without the token: %q", a)
		}
	}
	if cfgFile, _ := os.ReadFile(filepath.Join(x.srvGamma.Path, ".git", "config")); bytes.Contains(cfgFile, []byte(e2eToken)) {
		t.Fatal("the Forgejo token is in the server clone's git config")
	}

	// 8. A work project with uploads off: only its totals reach the server.
	addMacUsage(t, x.macEnv.db, x.shop.ID)
	if err := backlogAdd(x.macEnv.db, x.shop, "Secret shop feature"); err != nil {
		t.Fatal(err)
	}
	if err := x.mac.exporter.Export(); err != nil {
		t.Fatal(err)
	}
	if err := x.mac.client.Push(x.ctx); err != nil {
		t.Fatal(err)
	}
	rows := satRows(t, x.srvEnv.db)
	var shopRows []string
	for _, r := range rows {
		if strings.Contains(r.payload, "shop") || strings.Contains(r.payload, x.shop.ID) || strings.Contains(r.key, x.shop.ID) {
			t.Fatalf("work content on the server: %+v", r)
		}
		if strings.HasPrefix(r.key, "yonder-") {
			shopRows = append(shopRows, r.kind)
		}
	}
	if strings.Join(shopRows, ",") != satellite.KindTotals {
		t.Fatalf("work rows on the server = %v (all: %+v)", shopRows, rows)
	}
	var n int
	if err := x.srvEnv.db.QueryRow(`SELECT COUNT(*) FROM usage WHERE msg_key LIKE '%shop-msg%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("work usage rows on the server: %d %v", n, err)
	}
	if _, body := x.browser("GET", "/api/agents", ""); strings.Contains(body, "shop") {
		t.Fatalf("work session on the server: %s", body)
	}
}

// TestE2EDeviceTokenCannotMarkAgent: the satellite's credentials (service
// token plus device token) can add items for a server-homed project, but
// cannot make anything run on the VM: no @agent through the MCP proxy, no
// browser routes.
func TestE2EDeviceTokenCannotMarkAgent(t *testing.T) {
	x := newE2E(t)
	x.moveHome()
	before, err := os.ReadFile(filepath.Join(x.srvGamma.Path, "BACKLOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	cs := x.macMCP()
	for _, args := range []map[string]any{
		{"title": "Sneak a run in", "owner": "agent"},
		{"title": "Ship to prod", "tags": []string{"prod"}},
	} {
		text, isErr := callMCP(t, cs, "backlog_add", args)
		if !isErr || !strings.Contains(text, "refused") {
			t.Fatalf("backlog_add %v over the proxy: error=%v %s", args, isErr, text)
		}
	}
	after, _ := os.ReadFile(filepath.Join(x.srvGamma.Path, "BACKLOG.md"))
	if !bytes.Equal(before, after) {
		t.Fatalf("a refused proxy call wrote the backlog:\n%s", after)
	}
	if text, isErr := callMCP(t, cs, "backlog_add", map[string]any{"title": "Plain task"}); isErr {
		t.Fatalf("a plain add must work: %s", text)
	}
	it := itemIn(t, x.srvGamma, "Plain task")

	// The device's credentials on browser routes: Access rejects the service
	// identity there before any handler runs.
	for _, r := range []struct{ method, path, body string }{
		{"POST", "/api/runs/" + x.srvGamma.ID + "/" + it.ID, "{}"},
		{"POST", "/api/items", `{"project":"` + x.srvGamma.ID + `","title":"x","owner":"agent"}`},
		{"POST", "/api/items/" + x.srvGamma.ID + "/" + it.ID + "/move", `{"status":"ready"}`},
		{"GET", "/api/devices", ""},
		{"GET", "/api/ask", ""},
		{"POST", "/api/ask/messages", `{"text":"gamma: sneak in"}`},
		{"POST", "/api/ask/messages/1/apply", `{"action":"file_run"}`},
		{"POST", "/api/ask/clear", "{}"},
	} {
		if code, body := x.device(r.method, r.path, r.body); code != http.StatusForbidden {
			t.Fatalf("%s %s with the device's credentials: %d %s", r.method, r.path, code, body)
		}
	}
	// Without any credentials Cloudflare sends the request to its login.
	req, _ := http.NewRequest("POST", x.edge.URL+"/api/runs/"+x.srvGamma.ID+"/"+it.ID, strings.NewReader("{}"))
	if code, _ := x.send(req); code != http.StatusFound {
		t.Fatalf("anonymous run: %d", code)
	}
	if runs, _ := dispatch.ListRuns(x.srvEnv.db); len(runs) != 0 {
		t.Fatalf("runs started: %+v", runs)
	}
	// The owner's browser session can.
	if code, body := x.browser("POST", "/api/runs/"+x.srvGamma.ID+"/"+it.ID, "{}"); code != 200 {
		t.Fatalf("The owner's run: %d %s", code, body)
	}
	x.srv.d.Wait()
}

type satRow struct{ kind, key, payload string }

func satRows(t *testing.T, db *state.DB) []satRow {
	t.Helper()
	rows, err := db.Query(`SELECT kind, key, payload FROM sat_state ORDER BY kind, key`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []satRow
	for rows.Next() {
		var r satRow
		if err := rows.Scan(&r.kind, &r.key, &r.payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func addMacUsage(t *testing.T, db *state.DB, projectID string) {
	t.Helper()
	now := time.Now()
	if _, err := db.Exec(`INSERT INTO usage (tool, session, msg_key, project_id, model, ts, input, output) VALUES ('claude', 'shop-session', 'shop-msg-1', ?, 'claude-opus-5-5', ?, 1000, 100)`,
		projectID, now.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO agent_sessions (tool, session, project_id, model, state, state_since, last_action, last_seen, origin, cwd)
		VALUES ('claude', 'shop-session', ?, 'claude-opus-5-5', 'working', ?, 'Edit cart.go', ?, 'owner', '/x/shop')`,
		projectID, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

func backlogAdd(db *state.DB, p projects.Project, title string) error {
	_, err := actions.Add(actions.Deps{DB: db}, p, backlog.Item{Kind: backlog.KindTask, Title: title, Status: backlog.Ready})
	return err
}

// The production passkey closures in buildServe: a session signed in with
// TOTP (or from before the login method was recorded) may not change
// connector secrets, devices or the Forgejo host key; a passkey session may.
func TestE2EWritesNeedPasskeySession(t *testing.T) {
	x := newE2E(t)
	as := func(cookie string, method, path, body string) (int, string) {
		x.cookie = cookie
		return x.browser(method, path, body)
	}
	totp, err := x.srv.auth.NewSessionVia("e2e browser", auth.MethodTOTP)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := x.srv.auth.NewSession("e2e browser")
	if err != nil {
		t.Fatal(err)
	}
	pk, err := x.srv.auth.NewSessionVia("e2e browser", auth.MethodPasskey)
	if err != nil {
		t.Fatal(err)
	}
	writes := []struct{ method, path, body string }{
		{http.MethodPut, "/api/connectors/claude/secret", `{"value":"sk-ant-oat01-e2e-not-a-real-token"}`},
		{http.MethodPost, "/api/devices/pair", `{"name":"laptop"}`},
		{http.MethodPost, "/api/connectors/forgejo/host-key/scan", `{"fingerprint":"SHA256:x"}`},
		// authority to run work on the VM (T-43): allowing a project's agents, singly or in bulk
		{http.MethodPost, "/api/projects/any/dispatch-hold", `{"hold":false}`},
		{http.MethodPost, "/api/projects/dispatch-hold", `{"ids":["any"],"hold":false}`},
		{http.MethodPut, "/api/telegram/autostart", `{"on":true}`},
	}
	for _, s := range []struct{ name, cookie string }{{"totp", totp}, {"no method", legacy}} {
		for _, w := range writes {
			code, body := as(s.cookie, w.method, w.path, w.body)
			if code != http.StatusForbidden || !strings.Contains(body, "passkey") {
				t.Fatalf("%s session: %s %s = %d %s, want 403 naming the passkey", s.name, w.method, w.path, code, body)
			}
		}
	}
	// A passkey session passes the gate (the secret is stored, a code is made).
	if code, body := as(pk, http.MethodPut, "/api/connectors/claude/secret", writes[0].body); code != http.StatusOK || !strings.Contains(body, `"stored_in"`) {
		t.Fatalf("passkey session: PUT secret = %d %s", code, body)
	}
	if code, body := as(pk, http.MethodPost, "/api/devices/pair", writes[1].body); code != http.StatusOK || !strings.Contains(body, `"code"`) {
		t.Fatalf("passkey session: pair = %d %s", code, body)
	}
}
