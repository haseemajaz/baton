package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"baton/internal/config"
	"baton/internal/credentials"
)

const cliSecret = "CLI-SECRET-VALUE-77"

func withConnectorIO(t *testing.T, stdin string, tty bool, hidden func(string) (string, error)) *credentials.Memory {
	t.Helper()
	mem := credentials.NewMemory()
	old := connectorDeps
	t.Cleanup(func() { connectorDeps = old })
	connectorDeps = func() connectorIO {
		return connectorIO{
			stdin:      strings.NewReader(stdin),
			tty:        func() bool { return tty },
			readHidden: hidden,
			creds:      func(config.Config) credentials.Store { return mem },
			exec: func(_ context.Context, name string, args ...string) ([]byte, error) {
				return []byte("ok from " + name), nil
			},
		}
	}
	return mem
}

func runCode(args ...string) (int, string) {
	var b bytes.Buffer
	code := run(args, &b)
	return code, b.String()
}

func TestConnectorSetReadsStdin(t *testing.T) {
	newHome(t)
	mem := withConnectorIO(t, cliSecret+"\n", false, nil)
	code, out := runCode("connector", "set", "claude")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if v, err := mem.Get("claude-token"); err != nil || v != cliSecret {
		t.Errorf("stored = %q, %v (trailing newline must go)", v, err)
	}
	if strings.Contains(out, cliSecret) {
		t.Errorf("output echoes the secret: %s", out)
	}
	if !strings.Contains(out, "stored in memory") {
		t.Errorf("output does not say where the secret went: %s", out)
	}
	// The listing shows set/not set, never the value.
	code, out = runCode("connector", "list")
	if code != 0 || strings.Contains(out, cliSecret) || !strings.Contains(out, "claude") {
		t.Fatalf("list: %d %s", code, out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "claude ") && !strings.Contains(line, "secret set") {
			t.Errorf("claude line: %q", line)
		}
		if strings.HasPrefix(line, "forgejo ") && !strings.Contains(line, "secret not set") {
			t.Errorf("forgejo line: %q", line)
		}
	}
	if _, js := runCode("connector", "list", "--json"); !strings.Contains(js, `"connectors"`) || strings.Contains(js, cliSecret) {
		t.Errorf("json: %s", js)
	}
}

func TestConnectorSetRefusals(t *testing.T) {
	newHome(t)
	mem := withConnectorIO(t, "", false, nil)
	if code, _ := runCode("connector", "set", "claude"); code == 0 {
		t.Error("empty stdin accepted")
	}
	if code, _ := runCode("connector", "set", "nope"); code == 0 {
		t.Error("unknown connector accepted")
	}
	if code, _ := runCode("connector", "set", "brain"); code == 0 {
		t.Error("connector without secret accepted")
	}
	if code, _ := runCode("connector", "set"); code != 2 {
		t.Errorf("no name = %d, want 2", code)
	}
	if mem.Has("claude-token") {
		t.Error("something was stored")
	}

	// A terminal is read with echo off; when echo cannot be turned off, refuse.
	withConnectorIO(t, cliSecret, true, func(string) (string, error) { return "", errors.New("stty -echo failed") })
	code, out := runCode("connector", "set", "claude")
	if code == 0 {
		t.Errorf("tty without echo control accepted: %s", out)
	}
	mem = withConnectorIO(t, "", true, func(string) (string, error) { return cliSecret + "\n", nil })
	if code, out := runCode("connector", "set", "claude"); code != 0 || strings.Contains(out, cliSecret) {
		t.Fatalf("tty hidden read: %d %s", code, out)
	}
	if v, _ := mem.Get("claude-token"); v != cliSecret {
		t.Errorf("stored = %q", v)
	}
}

func TestConnectorConfigAndTest(t *testing.T) {
	newHome(t)
	withConnectorIO(t, "", false, nil)
	if code, out := runCode("connector", "config", "forgejo", "token="+cliSecret); code == 0 || strings.Contains(out, cliSecret) {
		t.Errorf("secret-like key accepted: %d %s", code, out)
	}
	if code, _ := runCode("connector", "config", "forgejo", "novalue"); code != 2 {
		t.Errorf("bad pair = %d, want 2", code)
	}
	code, out := runCode("connector", "config", "tailscale", "hostname=baton-vm")
	if code != 0 || !strings.Contains(out, "tailscale hostname=baton-vm") {
		t.Fatalf("config: %d %s", code, out)
	}
	// Test: the fake exec answers "ok from tailscale", which is not JSON, so it fails.
	code, out = runCode("connector", "test", "tailscale")
	if code != 1 || !strings.Contains(out, "tailscale: failing") {
		t.Errorf("test: %d %s", code, out)
	}
	if code, _ := runCode("connector", "test", "nope"); code != 1 {
		t.Errorf("unknown test = %d", code)
	}
	if code, _ := runCode("connector"); code != 2 {
		t.Errorf("bare = %d", code)
	}
	if code, _ := runCode("connector", "bogus"); code != 2 {
		t.Errorf("bogus = %d", code)
	}
}

// TestConnectorSetRefusesRootOffServer: root on Linux outside the server role
// would write root's own plaintext credential files, which serve never reads.
func TestConnectorSetRefusesRootOffServer(t *testing.T) {
	home := newHome(t)
	mem := withConnectorIO(t, cliSecret+"\n", false, nil)
	old := connectorDeps
	connectorDeps = func() connectorIO {
		c := old()
		c.goos, c.euid = "linux", func() int { return 0 }
		return c
	}
	code, out := runCode("connector", "set", "claude")
	if code == 0 || mem.Has("claude-token") {
		t.Fatalf("root outside the server role stored a secret: %d %s", code, out)
	}
	// As root in the server role it is allowed (sudo on the VM is still
	// discouraged, but the files land where serve reads them).
	writeServerConfig(t, home)
	if code, out := runCode("connector", "set", "claude"); code != 0 || !mem.Has("claude-token") {
		t.Fatalf("server role: %d %s", code, out)
	}
}
