package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/satellite"
	"baton/internal/state"
)

// pairServer is a server role with the satellite routes behind httptest.
func pairServer(t *testing.T) (*satellite.Server, *httptest.Server) {
	t.Helper()
	sdb, err := state.Open(filepath.Join(t.TempDir(), "server.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sdb.Close() })
	srv := &satellite.Server{DB: sdb, Cfg: config.Default(),
		Identity: func(*http.Request) (string, bool) { return "owner@example.com", true },
		Passkey:  func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	srv.Routes(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return srv, ts
}

func withSatCreds(t *testing.T) *credentials.Memory {
	t.Helper()
	mem := credentials.NewMemory()
	oldStore, oldIn := credentialStore, satelliteStdin
	credentialStore = func(config.Config) (credentials.Store, error) { return mem, nil }
	t.Cleanup(func() { credentialStore, satelliteStdin = oldStore, oldIn })
	return mem
}

func TestSatelliteJoinWithCodeOnANewMachine(t *testing.T) {
	home := newHome(t)
	noConfig(t) // a new machine has no config file yet
	srv, ts := pairServer(t)
	mem := withSatCreds(t)

	// Access first, before any config names the server.
	satelliteStdin = strings.NewReader("cid.access\nsvc-secret-value\n")
	out := runOK(t, "satellite", "access")
	if !strings.Contains(out, "join --server") || strings.Contains(out, "svc-secret-value") {
		t.Fatalf("access output: %s", out)
	}

	code, _, err := srv.NewPairCode("laptop", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := runCode("satellite", "join", "--server", ts.URL); c == 0 {
		t.Fatal("join with --server only succeeded")
	}
	if c, _ := runCode("satellite", "join", "--server", "http://example.com", "--code", code); c == 0 {
		t.Fatal("join over plain http to a public host succeeded")
	}
	out = runOK(t, "satellite", "join", "--server", ts.URL+"/", "--code", strings.ToLower(code))
	tok, err := mem.Get(satellite.CredDeviceToken)
	if err != nil || !strings.HasPrefix(tok, "bt1.d-") {
		t.Fatalf("token = %q, %v", tok, err)
	}
	if strings.Contains(out, tok) {
		t.Fatal("join printed the token")
	}
	if !strings.Contains(out, "paired as d-") || !strings.Contains(out, "created ") || !strings.Contains(out, "connected to "+ts.URL) {
		t.Fatalf("join output: %s", out)
	}
	cfgPath := filepath.Join(home, ".config", "baton", "config.toml")
	fi, err := os.Stat(cfgPath)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("config: %v %v", fi, err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Role != config.RoleSatellite || cfg.Satellite.ServerURL != ts.URL || cfg.Satellite.Device != "laptop" || config.Validate(cfg) != nil {
		t.Fatalf("config = %+v", cfg.Satellite)
	}
	// The code is used up.
	if c, _ := runCode("satellite", "join", "--server", ts.URL, "--code", code); c == 0 {
		t.Fatal("a used code paired again")
	}
	// Joining again with a new code keeps the config.
	code2, _, _ := srv.NewPairCode("laptop", "m")
	if out := runOK(t, "satellite", "join", "--server", ts.URL, "--code", code2); !strings.Contains(out, "unchanged") {
		t.Fatalf("second join: %s", out)
	}
}

func TestSatelliteJoinWithCodeRefusesALocalConfig(t *testing.T) {
	home := newHome(t)
	srv, ts := pairServer(t)
	mem := withSatCreds(t)
	body := "role = \"local\"\nport = 7500\n"
	writeSatConfig(t, home, body)
	code, _, err := srv.NewPairCode("mac", "m")
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := runCode("satellite", "join", "--server", ts.URL, "--code", code); c == 0 {
		t.Fatal("join rewrote a local config")
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".config", "baton", "config.toml")); string(b) != body {
		t.Fatalf("config changed: %s", b)
	}
	if mem.Has(satellite.CredDeviceToken) {
		t.Fatal("token stored although the config was refused")
	}
	// The refusal happened before the exchange: the code still works.
	if _, _, _, err := srv.RedeemPairCode(code); err != nil {
		t.Fatalf("code used by a refused join: %v", err)
	}
}

func TestSatelliteJoinWithCodeEditsAConfigWithoutRole(t *testing.T) {
	home := newHome(t)
	srv, ts := pairServer(t)
	withSatCreds(t)
	writeSatConfig(t, home, "port = 7500\n[models]\nreviewer = \"opus\"\n")
	code, _, _ := srv.NewPairCode("mac", "m")
	out := runOK(t, "satellite", "join", "--server", ts.URL, "--code", code)
	if !strings.Contains(out, "edited ") {
		t.Fatalf("join output: %s", out)
	}
	cfg, err := config.Load(filepath.Join(home, ".config", "baton", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Role != config.RoleSatellite || cfg.Port != 7500 || cfg.Models.Reviewer != "opus" || cfg.Satellite.Device != "mac" {
		t.Fatalf("edited config = %+v", cfg)
	}
}

func TestSatelliteJoinWithCodeAccessRedirect(t *testing.T) {
	newHome(t)
	noConfig(t) // a new machine has no config file yet
	withSatCreds(t)
	// Cloudflare Access answers with a redirect to its login page.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://team.cloudflareaccess.com/login", http.StatusFound)
	}))
	defer ts.Close()
	if c, _ := runCode("satellite", "join", "--server", ts.URL, "--code", "ABCDE-FGH12"); c == 0 {
		t.Fatal("join succeeded through an Access redirect")
	}
	if _, err := os.Stat(config.DefaultPath()); err == nil {
		t.Fatal("config written although pairing failed")
	}
}

// noConfig removes the config file newHome writes.
func noConfig(t *testing.T) {
	t.Helper()
	if err := os.Remove(config.DefaultPath()); err != nil {
		t.Fatal(err)
	}
}
