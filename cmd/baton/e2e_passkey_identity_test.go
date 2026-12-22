package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/auth"
	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/dispatch"
)

// TestE2EPasskeyIdentity runs the server role without Cloudflare Access (server.identity = "passkey",
// T-54) behind a plain reverse proxy: the Baton session is the identity, writes that change trust still need
// a passkey session, and the satellite routes take the device token alone.
func TestE2EPasskeyIdentity(t *testing.T) {
	root := t.TempDir()
	gitconfig := filepath.Join(root, "gitconfig")
	if err := os.WriteFile(gitconfig, []byte("[user]\n\tname = Test\n\temail = test@example.invalid\n[maintenance]\n\tauto = false\n[gc]\n\tauto = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"HOME": filepath.Join(root, "home"), "GIT_CONFIG_GLOBAL": gitconfig,
		"GIT_CONFIG_NOSYSTEM": "1", "CREDENTIALS_DIRECTORY": ""} {
		t.Setenv(k, v)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	fg := httptest.NewServer(&fakeForgejo{t: t, root: filepath.Join(root, "forgejo")})
	t.Cleanup(fg.Close)

	sc := config.Default()
	sc.Role = config.RoleServer
	sc.Dispatch.MinFreeDiskPercent, sc.Dispatch.MinMemAvailableMB = 0, 0
	sc.Git = config.GitCfg{Name: "Baton Test", Email: "baton@example.invalid"}
	sc.Egress.Listen = "127.0.0.1:0"
	sc.AgentTools.Listen = "127.0.0.1:0"
	sc.DataDir = filepath.Join(root, "srv", "data")
	sc.VaultPath = filepath.Join(root, "srv", "vault")
	sc.BatonRepo = filepath.Join(root, "srv", "none")
	sc.Roots = []config.Root{{Path: filepath.Join(root, "srv", "repos"), Profile: "private"}}
	sc.Server = config.ServerCfg{Identity: config.IdentityPasskey, PublicHost: e2eHost, AllowedEmail: e2eEmail,
		ReposDir: filepath.Join(root, "srv", "repos"), WorktreesDir: filepath.Join(root, "srv", "worktrees"),
		ForgejoURL: fg.URL, ForgejoOwner: "baton", CredentialsDir: filepath.Join(root, "srv", "creds")}
	if err := config.Validate(sc); err != nil {
		t.Fatal(err)
	}
	creds := credentials.NewMemory()
	if err := creds.Set("forgejo-token", e2eToken); err != nil {
		t.Fatal(err)
	}
	ev := openTestEnv(t, sc)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := buildServe(ctx, ev, log, 7420, serveDeps{Creds: creds, Notify: &sentLog{}, HTTP: &http.Client{Timeout: 10 * time.Second},
		Runner: func(string) dispatch.Runner { return fakeAgent{t: t} },
		Check:  func(context.Context, string) (bool, string) { return true, "ok" }})
	if err != nil {
		t.Fatal(err)
	}
	// The reverse proxy: TLS ends here, the Host is passed through, nothing is added.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = e2eHost
		srv.handler.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)

	send := func(method, path, body, cookie, bearer string, extra map[string]string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, proxy.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if cookie != "" {
			req.Header.Set("Cookie", auth.SessionCookieName+"="+cookie)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if method != http.MethodGet {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "https://"+e2eHost)
		}
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	pk, err := srv.auth.NewSessionVia("e2e browser", auth.MethodPasskey)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := srv.auth.NewSessionVia("e2e browser", auth.MethodRecovery)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := send(http.MethodGet, "/healthz", "", "", "", nil); code != http.StatusOK {
		t.Fatalf("/healthz: %d", code)
	}
	// A forged Access header is no identity: without a session the API refuses.
	if code, body := send(http.MethodGet, "/api/overview", "", "", "", map[string]string{auth.AccessHeader: "x.y.z"}); code != http.StatusUnauthorized {
		t.Fatalf("overview without session: %d %s", code, body)
	}
	if code, body := send(http.MethodGet, "/api/overview", "", pk, "", nil); code != http.StatusOK {
		t.Fatalf("overview with a passkey session: %d %s", code, body)
	}
	if code, body := send(http.MethodGet, "/auth/me", "", pk, "", nil); code != http.StatusOK ||
		!strings.Contains(body, `"identity":"passkey"`) || !strings.Contains(body, e2eEmail) || !strings.Contains(body, `"totp_login":false`) {
		t.Fatalf("me: %d %s", code, body)
	}
	// Trust-changing writes still need a passkey session; the owner identity reaches them in both kinds.
	if code, body := send(http.MethodPost, "/api/devices/pair", `{"name":"laptop"}`, rc, "", nil); code != http.StatusForbidden || !strings.Contains(body, "passkey") {
		t.Fatalf("pair from a recovery session: %d %s", code, body)
	}
	if code, body := send(http.MethodPost, "/api/devices/pair", `{"name":"laptop"}`, pk, "", nil); code != http.StatusOK || !strings.Contains(body, `"code"`) {
		t.Fatalf("pair from a passkey session: %d %s", code, body)
	}
	// The satellite: no service token exists here, the device token is the credential.
	_, token, err := srv.sat.PairDevice("mac")
	if err != nil {
		t.Fatal(err)
	}
	if code, body := send(http.MethodGet, "/api/sat/commands", "", "", token, nil); code != http.StatusOK {
		t.Fatalf("satellite with its device token: %d %s", code, body)
	}
	if code, _ := send(http.MethodGet, "/api/sat/commands", "", "", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("satellite without a device token: %d, want 401", code)
	}
	if code, _ := send(http.MethodGet, "/api/sat/commands", "", pk, "", nil); code != http.StatusUnauthorized {
		t.Fatalf("a browser session is no device token: %d, want 401", code)
	}
}
