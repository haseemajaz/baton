package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/satellite"
	"baton/internal/state"
)

func writeSatConfig(t *testing.T, home, body string) {
	t.Helper()
	dir := filepath.Join(home, ".config", "baton")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSatellitePairDevicesRevoke(t *testing.T) {
	home := newHome(t)
	if code, _ := runCode("satellite", "pair", "mac"); code == 0 {
		t.Fatal("pair succeeded in the local role")
	}
	writeSatConfig(t, home, "role = \"server\"\n")
	out := runOK(t, "satellite", "pair", "mac")
	id := regexp.MustCompile(`as (d-[0-9a-f]+)`).FindStringSubmatch(out)
	tok := regexp.MustCompile(`bt1\.d-[0-9a-f]+\.\S+`).FindString(out)
	if id == nil || tok == "" {
		t.Fatalf("pair output: %s", out)
	}
	if out := runOK(t, "satellite", "devices"); !strings.Contains(out, id[1]) || !strings.Contains(out, "active") {
		t.Errorf("devices: %s", out)
	}
	runOK(t, "satellite", "revoke", id[1])
	if out := runOK(t, "satellite", "devices"); !strings.Contains(out, "revoked") {
		t.Errorf("devices after revoke: %s", out)
	}
}

func TestSatelliteJoinStoresTokenFromStdin(t *testing.T) {
	home := newHome(t)
	// The server: a paired device behind httptest.
	sdb, err := state.Open(filepath.Join(t.TempDir(), "server.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sdb.Close() }()
	srv := &satellite.Server{DB: sdb, Cfg: config.Default()}
	_, token, err := srv.PairDevice("mac")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	srv.Routes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	writeSatConfig(t, home, "role = \"satellite\"\n[satellite]\nserver_url = \""+ts.URL+"\"\ndevice = \"mac\"\n")
	mem := credentials.NewMemory()
	oldStore, oldIn := credentialStore, satelliteStdin
	credentialStore = func(config.Config) (credentials.Store, error) { return mem, nil }
	t.Cleanup(func() { credentialStore, satelliteStdin = oldStore, oldIn })

	satelliteStdin = strings.NewReader("not a token\n")
	if code, _ := runCode("satellite", "join"); code == 0 {
		t.Error("join accepted garbage")
	}
	satelliteStdin = strings.NewReader(token + "\n")
	out := runOK(t, "satellite", "join")
	if got, _ := mem.Get(satellite.CredDeviceToken); got != token {
		t.Errorf("stored token %q", got)
	}
	if !strings.Contains(out, "connected") || !strings.Contains(out, "missing credential cf-access-client-id") ||
		!strings.Contains(out, "stored in memory") {
		t.Errorf("join output: %s", out)
	}
	if strings.Contains(out, token) {
		t.Error("join printed the token")
	}
	if !strings.Contains(out, "baton satellite access") {
		t.Errorf("join must point at `baton satellite access`: %s", out)
	}

	// The Access service token: two lines on stdin, never argv.
	for _, bad := range []string{"", "only-id\n", "id with space\nsecret\n", "id\n\n"} {
		satelliteStdin = strings.NewReader(bad)
		if code, _ := runCode("satellite", "access"); code == 0 {
			t.Errorf("access accepted %q", bad)
		}
	}
	if code, _ := runCode("satellite", "access", "cid.access"); code == 0 {
		t.Error("access took an argument")
	}
	satelliteStdin = strings.NewReader("cid.access\nsvc-secret-value\n")
	out = runOK(t, "satellite", "access")
	id, _ := mem.Get(satellite.CredAccessClientID)
	sec, _ := mem.Get(satellite.CredAccessSecret)
	if id != "cid.access" || sec != "svc-secret-value" {
		t.Errorf("stored %q %q", id, sec)
	}
	if strings.Contains(out, "svc-secret-value") || !strings.Contains(out, "connected") || !strings.Contains(out, "stored in memory") {
		t.Errorf("access output: %s", out)
	}
}

func TestHomeUploadAndStatus(t *testing.T) {
	newHome(t)
	runOK(t, "scan")
	runOK(t, "track", "alpha")
	runOK(t, "track", "gamma")
	if out := runOK(t, "home", "status"); !strings.Contains(out, "uploads off") {
		t.Errorf("status: %s", out)
	}
	runOK(t, "home", "upload", "alpha", "on")
	if out := runOK(t, "home", "status"); !strings.Contains(out, "uploads on") {
		t.Errorf("status after upload on: %s", out)
	}
	if code, _ := runCode("home", "upload", "gamma", "on"); code == 0 {
		t.Error("upload switch accepted for a private project")
	}
	if code, _ := runCode("home", "move", "gamma"); code == 0 {
		t.Error("home move ran outside the satellite role")
	}
}
