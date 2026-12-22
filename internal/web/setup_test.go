package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/connectors"
	"baton/internal/credentials"
	"baton/internal/satellite"
	"baton/internal/settings"
)

type setupResp struct {
	Role     string
	Complete bool
	Done     int
	Total    int
	Steps    []setupStep
}

func getSetup(t *testing.T, s *Server) setupResp {
	t.Helper()
	rec := do(t, s.Handler(), "GET", "/api/setup", "")
	if rec.Code != 200 {
		t.Fatalf("GET /api/setup = %d %s", rec.Code, rec.Body)
	}
	var out setupResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func step(t *testing.T, r setupResp, id string) setupStep {
	t.Helper()
	for _, s := range r.Steps {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no step %q in %+v", id, r.Steps)
	return setupStep{}
}

func TestSetupServer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		auth  func() (AuthState, error)
		ok    []string // connectors stored with status ok
		fail  []string // connectors stored failing
		check func(t *testing.T, r setupResp)
	}{
		{name: "fresh install", auth: func() (AuthState, error) { return AuthState{}, nil },
			check: func(t *testing.T, r setupResp) {
				if r.Complete || r.Done != 0 || r.Role != "server" {
					t.Errorf("fresh = %+v", r)
				}
				if st := step(t, r, "login"); st.Status != StepTodo || st.Action.Label != "Add a passkey" {
					t.Errorf("login = %+v", st)
				}
				eng := step(t, r, "engine")
				if eng.Status != StepTodo || !slices.Contains(eng.Connectors, "gemini") || !slices.Contains(eng.Connectors, "claude") ||
					slices.Contains(eng.Connectors, "forgejo") || eng.Action.Kind != "connectors" {
					t.Errorf("engine = %+v", eng)
				}
				if st := step(t, r, "notify"); st.Status != StepOptional || st.Required {
					t.Errorf("notify = %+v", st)
				}
				if st := step(t, r, "runner"); st.Status != StepTodo || st.Action.Command == "" {
					t.Errorf("runner = %+v", st)
				}
				if st := step(t, r, "devices"); st.Status != StepAttn || st.Action.Kind != "add-device" {
					t.Errorf("devices without access client id = %+v", st)
				}
			}},
		{name: "engines: one ok is enough, a failing one is attention elsewhere",
			auth: func() (AuthState, error) { return AuthState{Passkeys: 1, TOTP: true, RecoveryLeft: 8}, nil },
			ok:   []string{"codex"}, fail: []string{"forgejo"},
			check: func(t *testing.T, r setupResp) {
				if st := step(t, r, "login"); st.Status != StepDone {
					t.Errorf("login = %+v", st)
				}
				if st := step(t, r, "engine"); st.Status != StepDone {
					t.Errorf("engine = %+v", st)
				}
				if st := step(t, r, "forgejo"); st.Status != StepAttn || st.Action.Label != "Fix" {
					t.Errorf("forgejo = %+v", st)
				}
			}},
		{name: "no recovery codes", auth: func() (AuthState, error) { return AuthState{Passkeys: 2, TOTP: true}, nil },
			check: func(t *testing.T, r setupResp) {
				if st := step(t, r, "login"); st.Status != StepAttn {
					t.Errorf("login = %+v", st)
				}
			}},
		{name: "auth unreadable", auth: func() (AuthState, error) { return AuthState{}, errors.New("db locked") },
			check: func(t *testing.T, r setupResp) {
				if st := step(t, r, "login"); st.Status != StepAttn {
					t.Errorf("login = %+v", st)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newServer(t)
			s.Cfg.Role = "server"
			s.Connectors = &connectors.Registry{DB: s.DB, Creds: credentials.NewMemory(), Home: t.TempDir()}
			s.Auth = tc.auth
			for _, n := range tc.ok {
				if _, err := s.DB.Exec(`INSERT INTO connectors(name, kind, config, status, checked_at, detail) VALUES(?, ?, '{}', 'ok', 1, '')`, n, n); err != nil {
					t.Fatal(err)
				}
			}
			for _, n := range tc.fail {
				if _, err := s.DB.Exec(`INSERT INTO connectors(name, kind, config, status, checked_at, detail) VALUES(?, ?, '{}', 'failing', 1, 'x')`, n, n); err != nil {
					t.Fatal(err)
				}
			}
			tc.check(t, getSetup(t, s))
		})
	}
}

func TestSetupLocalAndSatellite(t *testing.T) {
	s, _ := newServer(t)
	r := getSetup(t, s)
	if r.Role != "local" {
		t.Fatalf("role = %q", r.Role)
	}
	for _, id := range []string{"engine", "hooks", "track", "dispatch", "first-run"} {
		st := step(t, r, id)
		if st.Action.Label == "" || st.Status == "" {
			t.Errorf("%s has no action or status: %+v", id, st)
		}
	}
	s.Cfg.Role = "satellite"
	s.Cfg.Satellite.ServerURL = "https://baton.example.com"
	r = getSetup(t, s)
	link := step(t, r, "server-link")
	if link.Status != StepTodo || link.Action.Command != "baton satellite join --server https://baton.example.com --code <code from Add device>" {
		t.Fatalf("server-link = %+v", link)
	}
}

// The brain vault step: optional while no vault was named, a warning once the owner named one that is missing.
func TestSetupBrainStepOptionalUntilAVaultIsNamed(t *testing.T) {
	s, _ := newServer(t)
	s.Vault.Root = filepath.Join(t.TempDir(), "nope")
	s.Cfg.VaultPath = s.Vault.Root
	if st := step(t, getSetup(t, s), "brain"); st.Status != StepOptional {
		t.Fatalf("no vault named: %+v", st)
	}
	s.Cfg.VaultPathSet = true
	if st := step(t, getSetup(t, s), "brain"); st.Status != StepAttn {
		t.Fatalf("named vault missing: %+v", st)
	}
}

// A new install starts paused with a reason; Setup shows it and where Resume is.
func TestSetupDispatchStepShowsThePauseNote(t *testing.T) {
	s, _ := newServer(t)
	if err := settings.PauseDispatchWithNote(s.DB, "new install: check budgets in Setup, then Resume"); err != nil {
		t.Fatal(err)
	}
	st := step(t, getSetup(t, s), "dispatch")
	if st.Status != StepAttn || !strings.Contains(st.Detail, "new install: check budgets") || !strings.Contains(st.Detail, "Resume") {
		t.Fatalf("dispatch step = %+v", st)
	}
	if err := settings.SetDispatchPaused(s.DB, false); err != nil {
		t.Fatal(err)
	}
	if st := step(t, getSetup(t, s), "dispatch"); st.Status != StepDone {
		t.Fatalf("after resume: %+v", st)
	}
}

// With the engines registry wired, the engine step follows the Models
// view's readiness and points at it.
func TestSetupEngineStepFollowsModels(t *testing.T) {
	for _, role := range []string{"server", "local"} {
		t.Run(role, func(t *testing.T) {
			s, _ := newServer(t)
			s.Cfg.Role = role
			if role == "server" {
				s.Connectors = &connectors.Registry{DB: s.DB, Creds: credentials.NewMemory(), Home: t.TempDir()}
				s.Auth = func() (AuthState, error) { return AuthState{}, nil }
			}
			var ready []string
			s.EnginesReady = func(context.Context) []string { return ready }
			eng := step(t, getSetup(t, s), "engine")
			if eng.Status != StepTodo || (eng.Secondary == nil && eng.Action.Route != "models") {
				t.Fatalf("not ready: %+v", eng)
			}
			models := eng.Action
			if eng.Secondary != nil {
				models = *eng.Secondary
			}
			if models.Kind != "go" || models.Route != "models" {
				t.Fatalf("no way to the Models view: %+v", eng)
			}
			ready = []string{"Gemini CLI"}
			eng = step(t, getSetup(t, s), "engine")
			if eng.Status != StepDone || eng.Action.Route != "models" || eng.Secondary != nil || !strings.Contains(eng.Detail, "Gemini CLI") {
				t.Fatalf("ready: %+v", eng)
			}
		})
	}
}

type fakeProtection struct {
	mu       sync.Mutex
	warnings map[string][]string // owner/name -> warnings
	calls    []string
	// block holds each call until its context ends (a hanging Forgejo).
	block bool
}

func (f *fakeProtection) ProtectionWarnings(ctx context.Context, owner, name string) []string {
	f.mu.Lock()
	f.calls = append(f.calls, owner+"/"+name)
	w, block := f.warnings[owner+"/"+name], f.block
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return []string{"could not check: " + ctx.Err().Error()}
	}
	return w
}

// The Setup step lists moved repos whose default branch is unprotected, from
// what the move stored; loading Setup never calls Forgejo, the button does.
func TestSetupProtectionStep(t *testing.T) {
	s, _ := newServer(t)
	s.Cfg.Role = "server"
	s.Connectors = &connectors.Registry{DB: s.DB, Creds: credentials.NewMemory(), Home: t.TempDir()}
	s.Auth = func() (AuthState, error) { return AuthState{}, nil }
	fp := &fakeProtection{warnings: map[string][]string{"baton/beta": {"baton/beta: branch main is not protected. Do this by hand: Settings > Branches"}}}
	s.Protection = fp
	s.Identity = func(*http.Request) (string, bool) { return "owner@example.com", true }

	if st := step(t, getSetup(t, s), "protection"); st.Status != StepDone || st.Required || !strings.Contains(st.Detail, "No repo has been moved") {
		t.Fatalf("no moved repo = %+v", st)
	}
	add := func(id, repo string, checked int64, note string) {
		t.Helper()
		if _, err := s.DB.Exec(`INSERT INTO project_home (project_id, home, forgejo_repo, protection_checked, protection_note) VALUES (?, 'server', ?, ?, ?)`, id, repo, checked, note); err != nil {
			t.Fatal(err)
		}
	}
	// Moved before the check existed: optional, asks for a check.
	add("p-old", "baton/old", 0, "")
	if st := step(t, getSetup(t, s), "protection"); st.Status != StepOptional || st.Action.Kind != "check-protection" || st.Action.Label != "Check now" || !strings.Contains(st.Detail, "baton/old") {
		t.Fatalf("unchecked = %+v", st)
	}
	// An unprotected one needs attention and carries the manual step.
	add("p-beta", "baton/beta", 100, "baton/beta: branch main is not protected. Do this by hand: Settings > Branches")
	add("p-ok", "baton/ok", 100, "")
	st := step(t, getSetup(t, s), "protection")
	if st.Status != StepAttn || !strings.Contains(st.Detail, "1 of 3 moved repos") || !strings.Contains(st.Detail, "Do this by hand: Settings > Branches") || st.Action.Label != "Check again" {
		t.Fatalf("unprotected = %+v", st)
	}
	if len(fp.calls) != 0 {
		t.Fatalf("loading Setup called Forgejo: %v", fp.calls)
	}

	// Check again: Forgejo is called once per moved repo and the result is stored.
	fp.warnings = nil // the owner protected them meanwhile
	if rec := do(t, s.Handler(), "POST", "/api/setup/protection/check", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"checked":3`) || !strings.Contains(rec.Body.String(), `"attention":0`) {
		t.Fatalf("check = %d %s", rec.Code, rec.Body)
	}
	slices.Sort(fp.calls)
	if !slices.Equal(fp.calls, []string{"baton/beta", "baton/ok", "baton/old"}) {
		t.Fatalf("calls = %v", fp.calls)
	}
	if st := step(t, getSetup(t, s), "protection"); st.Status != StepDone || !strings.Contains(st.Detail, "All 3 moved repos") {
		t.Fatalf("after recheck = %+v", st)
	}
	var ev string
	_ = s.DB.QueryRow(`SELECT text FROM events WHERE kind = 'home' ORDER BY id DESC LIMIT 1`).Scan(&ev)
	if !strings.Contains(ev, "re-checked by owner@example.com") {
		t.Fatalf("audit = %q", ev)
	}

	// A request that ends mid-check stores nothing: a result caused by the
	// cancellation says nothing about the repos.
	if _, err := s.DB.Exec(`UPDATE project_home SET protection_checked = 7, protection_note = ''`); err != nil {
		t.Fatal(err)
	}
	fp.block, fp.calls = true, nil
	ctx, cancelReq := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "http://127.0.0.1:7420/api/setup/protection/check", nil).WithContext(ctx)
	req.Host = "127.0.0.1:7420"
	time.AfterFunc(100*time.Millisecond, cancelReq)
	s.Handler().ServeHTTP(httptest.NewRecorder(), req)
	sts, err := satellite.ProtectionStates(s.DB)
	if err != nil || len(sts) != 3 {
		t.Fatalf("states = %+v %v", sts, err)
	}
	for _, p := range sts {
		if p.Checked != 7 || p.Note != "" {
			t.Fatalf("a cancelled check stored %+v", p)
		}
	}
	fp.block = false

	// Without the owner's identity, or without a checker, nothing is called.
	s.Identity = func(*http.Request) (string, bool) { return "", false }
	fp.calls = nil
	if rec := do(t, s.Handler(), "POST", "/api/setup/protection/check", ""); rec.Code != 403 || len(fp.calls) != 0 {
		t.Fatalf("no identity = %d, calls %v", rec.Code, fp.calls)
	}
	s.Identity = func(*http.Request) (string, bool) { return "owner@example.com", true }
	s.Protection = nil
	if rec := do(t, s.Handler(), "POST", "/api/setup/protection/check", ""); rec.Code != 501 {
		t.Fatalf("no checker = %d", rec.Code)
	}
	s.Cfg.Role = "local"
	if rec := do(t, s.Handler(), "POST", "/api/setup/protection/check", ""); rec.Code != 409 {
		t.Fatalf("local role = %d", rec.Code)
	}
}

// TestSetupPasskeyMode: without Cloudflare Access (server.identity = "passkey", T-54) there is no service token for
// devices to carry and an authenticator code does not sign in, so neither is asked for.
func TestSetupPasskeyMode(t *testing.T) {
	s, _ := newServer(t)
	s.Cfg.Role = "server"
	s.Cfg.Server.Identity = "passkey"
	s.Connectors = &connectors.Registry{DB: s.DB, Creds: credentials.NewMemory(), Home: t.TempDir(), NoAccess: true}
	s.Auth = func() (AuthState, error) { return AuthState{Passkeys: 1, RecoveryLeft: 8}, nil }
	r := getSetup(t, s)
	login := step(t, r, "login")
	if login.Status != StepDone || strings.Contains(login.Title+login.Detail, "TOTP") {
		t.Errorf("login in passkey mode = %+v", login)
	}
	dev := step(t, r, "devices")
	if dev.Status != StepOptional || strings.Contains(dev.Detail, "access_service_client_id") {
		t.Errorf("devices in passkey mode = %+v", dev)
	}
}
