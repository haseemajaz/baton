package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/state"
)

// TestMCPStdio pipes JSON-RPC through `baton mcp` and checks that stdout
// carries only protocol messages and the log goes to <DataDir>/mcp.log.
func TestMCPStdio(t *testing.T) {
	home := newHome(t)
	runOK(t, "scan")
	t.Chdir(filepath.Join(home, "code", "work", "alpha"))

	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"project_info","arguments":{}}}`,
	}, "\n") + "\n"
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = stdinR, stdoutW
	t.Cleanup(func() { os.Stdin, os.Stdout = oldIn, oldOut })

	// Read responses; close stdin (ending the session) once every answer arrived, in any order.
	got := make(chan string)
	go func() {
		var b strings.Builder
		sc := bufio.NewScanner(stdoutR)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		closed := false
		for sc.Scan() {
			b.WriteString(sc.Text() + "\n")
			if all := b.String(); !closed && strings.Contains(all, `"id":1`) && strings.Contains(all, `"id":2`) && strings.Contains(all, `"id":3`) {
				_ = stdinW.Close()
				closed = true
			}
		}
		if !closed {
			_ = stdinW.Close()
		}
		got <- b.String()
	}()
	if _, err := stdinW.WriteString(in); err != nil {
		t.Fatal(err)
	}
	var sink bytes.Buffer
	code := run([]string{"mcp"}, &sink)
	_ = stdoutW.Close()
	out := <-got
	os.Stdin, os.Stdout = oldIn, oldOut
	if code != 0 {
		t.Fatalf("exit %d, stdout %s", code, out)
	}
	if sink.Len() != 0 {
		t.Errorf("wrote to the command writer: %q", sink.String())
	}
	byID := map[int]map[string]any{}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("non-JSON line on stdout: %q", l)
		}
		if id, ok := m["id"].(float64); ok {
			byID[int(id)] = m
		}
	}
	tools, _ := byID[2]["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 7 {
		t.Errorf("tools/list returned %d tools: %v", len(tools), byID[2])
	}
	res, _ := byID[3]["result"].(map[string]any)
	sc, _ := res["structuredContent"].(map[string]any)
	if res["isError"] == true || sc["name"] != "alpha" {
		t.Errorf("project_info: %v", byID[3])
	}
	logb, err := os.ReadFile(filepath.Join(home, ".local", "share", "baton", "mcp.log"))
	if err != nil || !strings.Contains(string(logb), `"msg":"tool call"`) {
		t.Errorf("mcp.log: %v %s", err, logb)
	}
}

func TestMCPRejectsArgs(t *testing.T) {
	newHome(t)
	if code := run([]string{"mcp", "extra"}, io.Discard); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
}

// TestMCPOptionsRemoteBySatelliteRole: `baton mcp` proxies the backlog of
// server-homed projects only in the satellite role.
func TestMCPOptionsRemoteBySatelliteRole(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	old := credentialStore
	credentialStore = func(config.Config) (credentials.Store, error) { return credentials.NewMemory(), nil }
	t.Cleanup(func() { credentialStore = old })
	for _, role := range []string{config.RoleLocal, config.RoleServer, config.RoleSatellite} {
		cfg := config.Default()
		cfg.Role = role
		o, err := mcpOptions(&env{cfg: cfg, db: db}, t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		if got := o.Remote != nil; got != (role == config.RoleSatellite) {
			t.Errorf("role %s: Remote set = %v", role, got)
		}
	}
}
