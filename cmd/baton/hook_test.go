package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func withStdin(t *testing.T, content string) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = f
	t.Cleanup(func() { os.Stdin = old; _ = f.Close() })
}

func writeConfig(t *testing.T, home, dataDir string) {
	t.Helper()
	dir := filepath.Join(home, ".config", "baton")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("data_dir = \""+dataDir+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestHookCommandAlwaysExitsZero(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ro := filepath.Join(t.TempDir(), "ro")
	if err := os.MkdirAll(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
	writeConfig(t, home, filepath.Join(ro, "data"))
	for _, tc := range []struct{ name, stdin string }{
		{"garbage", "\x00not json at all"},
		{"valid but unwritable", `{"session_id":"s1","cwd":"/x"}`},
		{"empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withStdin(t, tc.stdin)
			var out bytes.Buffer
			if code := run([]string{"hook", "Stop"}, &out); code != 0 {
				t.Fatalf("exit %d", code)
			}
			if out.Len() != 0 {
				t.Fatalf("hook wrote to stdout: %q", out.String())
			}
		})
	}
	// No event name and a broken config still exit 0.
	if err := os.WriteFile(filepath.Join(home, ".config", "baton", "config.toml"), []byte("data_dir = [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	withStdin(t, "{}")
	if code := run([]string{"hook"}, &bytes.Buffer{}); code != 0 {
		t.Fatalf("exit %d", code)
	}
}

func TestHookCommandAppendsToSpool(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	data := filepath.Join(home, "data")
	writeConfig(t, home, data)
	withStdin(t, `{"session_id":"s1","cwd":"/x","prompt":"SECRET PROMPT"}`)
	if code := run([]string{"hook", "UserPromptSubmit"}, &bytes.Buffer{}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	b, err := os.ReadFile(filepath.Join(data, "hooks", "spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"event":"UserPromptSubmit"`) || strings.Contains(string(b), "SECRET") {
		t.Fatalf("spool = %s", b)
	}
	// Garbage is logged to hook.log, not the spool.
	withStdin(t, "garbage")
	_ = run([]string{"hook", "Stop"}, &bytes.Buffer{})
	if l, err := os.ReadFile(filepath.Join(data, "hook.log")); err != nil || len(l) == 0 {
		t.Fatalf("hook.log = %q, %v", l, err)
	}
}

func TestHooksInstallCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeConfig(t, home, filepath.Join(home, "data"))
	settings := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := "{\n  \"model\": \"opus\"\n}\n"
	if err := os.WriteFile(settings, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	out := runOK(t, "hooks", "install", "--bin", "/x/baton")
	if !strings.Contains(out, "installed") {
		t.Fatalf("install output: %s", out)
	}
	if out := runOK(t, "hooks", "status"); !strings.Contains(out, "8/8") {
		t.Fatalf("status: %s", out)
	}
	if out := runOK(t, "hooks", "install", "--bin", "/x/baton"); !strings.Contains(out, "already") {
		t.Fatalf("second install: %s", out)
	}
	runOK(t, "hooks", "uninstall")
	if b, _ := os.ReadFile(settings); string(b) != orig {
		t.Fatalf("after uninstall: %q", b)
	}
	if code := run([]string{"hooks", "bogus"}, &bytes.Buffer{}); code != 2 {
		t.Fatalf("bogus subcommand exit %d", code)
	}
}
