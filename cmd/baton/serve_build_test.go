package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/dispatch"
)

// TestBuildServeLocalRoleUnchanged: the local role is the stage-2 serve:
// no Access wrap, no /healthz, no pool, no stage-3 loops or routes.
func TestBuildServeLocalRoleUnchanged(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	cfg := config.Default()
	cfg.DataDir = filepath.Join(root, "data")
	cfg.VaultPath = filepath.Join(root, "vault")
	cfg.BatonRepo = filepath.Join(root, "none")
	cfg.Roots = nil
	if err := config.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	e := openTestEnv(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sv, err := buildServe(ctx, e, slog.New(slog.NewTextHandler(io.Discard, nil)), 7420, serveDeps{})
	if err != nil {
		t.Fatal(err)
	}
	switch {
	// The one route of every role is the Models view's engines API.
	case sv.web.Wrap != nil || len(sv.web.Routes) != 1 || sv.web.Connectors != nil:
		t.Fatal("local role got stage-3 routes or the Access wrap")
	case sv.web.ReviewSync != nil || sv.web.ReviewPush != nil || sv.d.AfterRun != nil || sv.d.External != nil:
		t.Fatal("local role syncs, pushes or pools")
	case len(sv.loops) != 5 || sv.onBacklog != nil || sv.auth != nil || sv.client != nil:
		t.Fatalf("local role: %d loops (dispatch, agents, backlog, routines, reminders), extras set", len(sv.loops))
	}
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "http://127.0.0.1:7420"+path, nil)
		rec := httptest.NewRecorder()
		sv.handler.ServeHTTP(rec, req)
		return rec
	}
	if rec := get("/api/overview"); rec.Code != http.StatusOK {
		t.Errorf("GET /api/overview = %d", rec.Code)
	}
	// /healthz is not registered: the UI's fallback answers, as before.
	if body := get("/healthz").Body.String(); strings.Contains(body, "sync_age_s") {
		t.Errorf("local role serves /healthz: %s", body)
	}
}

// TestHealthzExemptFromAccess: in the server role /healthz answers without
// Access or a session (GET and HEAD, no query) and names nothing; any other
// path, or a query, needs Access.
func TestHealthzExemptFromAccess(t *testing.T) {
	x := newE2E(t)
	x.moveHome()
	for _, r := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/healthz", 200}, {"HEAD", "/healthz", 200},
		{"GET", "/healthz?x=1", 403}, {"POST", "/healthz", 403}, {"GET", "/healthz/", 403}, {"GET", "/api/overview", 403},
	} {
		req := httptest.NewRequest(r.method, "https://"+e2eHost+r.path, nil)
		rec := httptest.NewRecorder()
		x.srv.handler.ServeHTTP(rec, req) // straight to Baton, no Access assertion
		if rec.Code != r.want {
			t.Errorf("%s %s = %d, want %d", r.method, r.path, rec.Code, r.want)
		}
		if r.method == "GET" && r.want == 200 {
			body := rec.Body.String()
			for _, leak := range []string{"gamma", e2eToken, e2eClientID, e2eEmail} {
				if strings.Contains(body, leak) {
					t.Errorf("/healthz names %q: %s", leak, body)
				}
			}
		}
	}
}

// TestServeWithoutServiceClientID: with no Cloudflare service token
// configured the server role validates and starts, says the satellite link is
// off, and refuses every service-token identity on /api/sat/*.
func TestServeWithoutServiceClientID(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	acc := &fakeAccess{key: key, now: time.Now}
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.DataDir = filepath.Join(root, "data")
	cfg.VaultPath = filepath.Join(root, "vault")
	cfg.BatonRepo = filepath.Join(root, "none")
	cfg.Roots = nil
	cfg.Git = config.GitCfg{Name: "Baton Test", Email: "baton@example.invalid"}
	cfg.Server = config.ServerCfg{PublicHost: e2eHost, AccessTeam: e2eTeam + ".cloudflareaccess.com", AccessAud: e2eAud,
		AllowedEmail: e2eEmail, ReposDir: filepath.Join(root, "repos"), WorktreesDir: filepath.Join(root, "worktrees"),
		ForgejoURL: "https://git.example.invalid", ForgejoOwner: "baton", CredentialsDir: filepath.Join(root, "creds")}
	if err := config.Validate(cfg); err != nil {
		t.Fatalf("server config without access_service_client_id: %v", err)
	}
	var logs bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sv, err := buildServe(ctx, openTestEnv(t, cfg), slog.New(slog.NewTextHandler(&logs, nil)), 7420, serveDeps{
		Creds: credentials.NewMemory(), HTTP: &http.Client{Transport: routeJWKS{a: acc}, Timeout: 10 * time.Second},
		Runner: func(string) dispatch.Runner { return fakeAgent{t: t} }, Notify: &sentLog{},
		Check: func(context.Context, string) (bool, string) { return true, "ok" }})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "satellite link off: server.access_service_client_id not set") {
		t.Errorf("no startup line about the satellite link:\n%s", logs.String())
	}
	edge := httptest.NewServer(acc.edge(t, sv.handler))
	defer edge.Close()
	for _, path := range []string{"/api/sat/commands", "/api/sat/batch"} {
		method := http.MethodGet
		if path == "/api/sat/batch" {
			method = http.MethodPost
		}
		req, _ := http.NewRequest(method, edge.URL+path, strings.NewReader("{}"))
		req.Header.Set("CF-Access-Client-Id", e2eClientID)
		req.Header.Set("CF-Access-Client-Secret", e2eSecret)
		req.Header.Set("Authorization", "Bearer d-x.y")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s with a service token = %d, want 403", method, path, resp.StatusCode)
		}
	}
}
