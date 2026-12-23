package satellite

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/gitenv/gitenvtest"
	"baton/internal/projects"
	"baton/internal/state"
	"baton/internal/usage"
)

// TestMain points HOME at a temp dir so backlog lock files never land in the
// real ~/.local/share/baton.
func TestMain(m *testing.M) {
	gitenvtest.DropInjectedConfig()
	home, err := os.MkdirTemp("", "satellite-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_ = os.Setenv("HOME", home)
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

// bg is the context of tests that apply a command directly.
var bg = context.Background()

func newDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// addProject registers a tracked project in a temp dir with a .git dir.
func addProject(t *testing.T, db *state.DB, name, profile string) projects.Project {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := projects.Project{ID: projects.ID(dir), Path: dir, Name: name, Profile: profile, Git: true}
	if _, err := projects.Sync(db, []projects.Project{p}); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetTrack(db, p.ID, projects.TrackTracked); err != nil {
		t.Fatal(err)
	}
	p.Track = projects.TrackTracked
	return p
}

func addItem(t *testing.T, db *state.DB, p projects.Project, it backlog.Item) backlog.Item {
	t.Helper()
	if it.Kind == 0 {
		it.Kind = backlog.KindTask
	}
	added, err := actions.Add(actions.Deps{DB: db}, p, it)
	if err != nil {
		t.Fatal(err)
	}
	return added
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// serverEnv is a server with a paired device behind an httptest server.
type serverEnv struct {
	db     *state.DB
	srv    *Server
	ts     *httptest.Server
	device string
	token  string
	now    time.Time
}

func newServerEnv(t *testing.T) *serverEnv {
	t.Helper()
	e := &serverEnv{db: newDB(t), now: time.Date(2026, 12, 18, 10, 0, 0, 0, time.Local)}
	cfg := config.Default()
	e.srv = &Server{DB: e.db, Cfg: cfg, Now: func() time.Time { return e.now },
		ForgejoHosts: func() []string { return []string{"forgejo.test"} },
		Own:          func(time.Time) (float64, int) { return 0, 0 },
		Identity:     func(*http.Request) (string, bool) { return "owner@example.com", true },
		Passkey:      func(*http.Request) bool { return true }}
	var err error
	if e.device, e.token, err = e.srv.PairDevice("mac"); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	e.srv.Routes(mux)
	e.ts = httptest.NewServer(mux)
	t.Cleanup(e.ts.Close)
	return e
}

// do sends a JSON request with the device token; it returns status and body.
func (e *serverEnv) do(t *testing.T, method, path string, body any) (int, []byte) {
	t.Helper()
	return doReq(t, e.ts.URL, e.token, method, path, body)
}

func doReq(t *testing.T, base, token, method, path string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, base+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// homeOnServer marks p as server-homed under key on the server.
func homeOnServer(t *testing.T, db *state.DB, p projects.Project, key string) {
	t.Helper()
	if err := setHome(db, p.ID, HomeServer, key); err != nil {
		t.Fatal(err)
	}
}

// newClient returns a Mac client with credentials for e.
func newClient(t *testing.T, db *state.DB, serverURL, token string) *Client {
	t.Helper()
	creds := credentials.NewMemory()
	for k, v := range map[string]string{CredDeviceToken: token, CredAccessClientID: "cid", CredAccessSecret: "csecret"} {
		if err := creds.Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.Role = config.RoleSatellite
	cfg.Satellite = config.SatelliteCfg{ServerURL: serverURL, Device: "mac"}
	return &Client{DB: db, Cfg: cfg, Creds: creds, Outbox: &Outbox{DB: db},
		Own:    func(time.Time) (float64, int) { return 0, 0 },
		Prices: func() (usage.Prices, error) { return usage.SeedPrices(), nil }}
}

const testWork = "work"

// testCfg names testWork as the work profile.
var testCfg = config.Config{WorkProfileName: testWork}
