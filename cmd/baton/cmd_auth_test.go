package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/config"
	"baton/internal/credentials"
)

func writeServerConfig(t *testing.T, home string) {
	t.Helper()
	dir := filepath.Join(home, ".config", "baton")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := `role = "server"
[git]
name = "Baton Test"
email = "baton@example.invalid"
[server]
public_host = "baton.example.com"
access_team = "team"
access_aud = "aud"
allowed_email = "owner@example.com"
forgejo_url = "http://forgejo.test"
`
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAuthCommands(t *testing.T) {
	home := newHome(t)
	mem := credentials.NewMemory()
	orig := authCreds
	authCreds = func(config.Config) (credentials.Store, error) { return mem, nil }
	t.Cleanup(func() { authCreds = orig })

	// Enrolment only runs in the server role.
	var b bytes.Buffer
	if code := run([]string{"auth", "enroll"}, &b); code == 0 {
		t.Fatalf("enroll in local role succeeded: %s", b.String())
	}
	writeServerConfig(t, home)

	out := runOK(t, "auth", "enroll")
	if !strings.Contains(out, "https://baton.example.com/auth/enroll/") || !strings.Contains(out, "10 minutes") {
		t.Fatalf("enroll: %s", out)
	}
	// enroll creates the TOTP secret and the pepper up front: serve only
	// reads them. The secret itself is shown in the browser, not here.
	secret, _ := mem.Get("totp")
	if pep, _ := mem.Get("pepper"); secret == "" || pep == "" || strings.Contains(out, secret) {
		t.Fatalf("enroll did not create the secrets or printed one: %s", out)
	}
	if again := runOK(t, "auth", "enroll"); strings.Contains(again, "Created") {
		t.Fatalf("second enroll recreated secrets: %s", again)
	}
	if v, _ := mem.Get("totp"); v != secret {
		t.Fatal("second enroll replaced the TOTP secret")
	}
	out = runOK(t, "auth", "status")
	for _, want := range []string{"passkeys: 0", "totp: set", "recovery codes left: 0", "sessions: 0", "login: open"} {
		if !strings.Contains(out, want) {
			t.Fatalf("status lacks %q: %s", want, out)
		}
	}
	out = runOK(t, "auth", "reset-totp")
	if fresh, _ := mem.Get("totp"); fresh == secret {
		t.Fatal("reset-totp kept the secret")
	}
	secret, _ = mem.Get("totp")
	if secret == "" || !strings.Contains(out, secret) || !strings.Contains(out, "otpauth://totp/") {
		t.Fatalf("reset-totp: %s", out)
	}
	if out := runOK(t, "auth", "status"); !strings.Contains(out, "totp: set") {
		t.Fatalf("status after reset: %s", out)
	}
	if out := runOK(t, "auth", "sessions"); !strings.Contains(out, "no active sessions") {
		t.Fatalf("sessions: %s", out)
	}
	if out := runOK(t, "auth", "sessions", "--revoke-all"); !strings.Contains(out, "revoked 0 sessions") {
		t.Fatalf("revoke-all: %s", out)
	}
	b.Reset()
	if code := run([]string{"auth", "bogus"}, &b); code != 2 {
		t.Fatalf("unknown subcommand exited %d", code)
	}
}

// TestResetTOTPRefusedWithoutAccess: without Cloudflare Access an authenticator code does not sign in (T-54), so
// there is nothing to reset; the command says so and changes nothing.
func TestResetTOTPRefusedWithoutAccess(t *testing.T) {
	home := newHome(t)
	mem := credentials.NewMemory()
	orig := authCreds
	authCreds = func(config.Config) (credentials.Store, error) { return mem, nil }
	t.Cleanup(func() { authCreds = orig })
	writeServerConfig(t, home)
	p := filepath.Join(home, ".config", "baton", "config.toml")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(raw), "access_team = \"team\"\naccess_aud = \"aud\"\n", "identity = \"passkey\"\n", 1)
	if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	runOK(t, "auth", "enroll")
	before, _ := mem.Get("totp")
	var b bytes.Buffer
	if code := run([]string{"auth", "reset-totp"}, &b); code == 0 {
		t.Fatalf("reset-totp in passkey mode succeeded: %s", b.String())
	}
	if after, _ := mem.Get("totp"); after != before {
		t.Fatal("reset-totp in passkey mode changed the secret")
	}
}
