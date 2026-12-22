package main

import (
	"bytes"
	"strings"
	"testing"

	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/satellite"
)

// `baton home rekey` runs on the server only, takes exactly a project and an
// owner/repo, and does nothing without a token for Forgejo.
func TestHomeRekeyCommand(t *testing.T) {
	home := newHome(t)
	credentialStore = func(config.Config) (credentials.Store, error) { return credentials.NewMemory(), nil }
	t.Cleanup(func() {
		credentialStore = func(cfg config.Config) (credentials.Store, error) { return credentials.Default(cfg), nil }
	})

	var b bytes.Buffer
	if code := run([]string{"home", "rekey", "gamma", "home/gamma"}, &b); code == 0 {
		t.Fatalf("rekey in the local role succeeded: %s", b.String())
	}
	writeServerConfig(t, home)
	b.Reset()
	if code := run([]string{"home", "rekey", "gamma"}, &b); code != 2 {
		t.Fatalf("rekey with one argument exited %d: %s", code, b.String())
	}
	runOK(t, "scan")
	b.Reset()
	// Server role, no Forgejo credential: refused before anything is touched.
	if code := run([]string{"home", "rekey", "gamma", "home/gamma", "--yes"}, &b); code == 0 {
		t.Fatalf("rekey of a project that is not server-homed succeeded: %s", b.String())
	}
}

// A move that finds main unprotected prints the warning with the manual step,
// after the success line.
func TestPrintMovedWarnsAboutUnprotectedMain(t *testing.T) {
	var b strings.Builder
	printMoved(&b, "gamma", satellite.HomeCloneResponse{Key: "baton/gamma", ProjectID: "srv-1",
		Warnings: []string{"baton/gamma: branch main is not protected. Do this by hand: Settings > Branches"}})
	want := "gamma is now homed on the server as baton/gamma (server project srv-1); its backlog is written there\n" +
		"WARNING: baton/gamma: branch main is not protected. Do this by hand: Settings > Branches\n"
	if b.String() != want {
		t.Fatalf("output = %q, want %q", b.String(), want)
	}
	b.Reset()
	printMoved(&b, "gamma", satellite.HomeCloneResponse{Key: "baton/gamma", ProjectID: "srv-1"})
	if strings.Contains(b.String(), "WARNING") {
		t.Fatalf("a protected repo warns: %q", b.String())
	}
}

// `baton home adopt` runs on the server only and takes exactly one owner/repo.
func TestHomeAdoptCommandArguments(t *testing.T) {
	newHome(t)
	var b bytes.Buffer
	if code := run([]string{"home", "adopt"}, &b); code != 2 {
		t.Fatalf("adopt without a repo exited %d: %s", code, b.String())
	}
	b.Reset()
	if code := run([]string{"home", "adopt", "a/b", "c/d"}, &b); code != 2 {
		t.Fatalf("adopt with two repos exited %d: %s", code, b.String())
	}
	b.Reset()
	if code := run([]string{"home", "adopt", "labs/labs", "--yes"}, &b); code == 0 {
		t.Fatalf("adopt in the local role succeeded: %s", b.String())
	}
}
