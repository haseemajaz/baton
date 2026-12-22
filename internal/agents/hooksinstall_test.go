package agents

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type hookCmd struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

type hookGroup struct {
	Matcher string    `json:"matcher"`
	Hooks   []hookCmd `json:"hooks"`
}

func readHooks(t *testing.T, path string) map[string][]hookGroup {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Hooks map[string][]hookGroup `json:"hooks"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatalf("settings not valid JSON: %v\n%s", err, b)
	}
	return s.Hooks
}

func countBaton(groups []hookGroup, bin, event string) int {
	n := 0
	for _, g := range groups {
		for _, h := range g.Hooks {
			if h.Command == bin+" hook "+event && h.Type == "command" && h.Timeout == 5 {
				n++
			}
		}
	}
	return n
}

func TestInstallClaudeHooksIdempotentAndKeepsExisting(t *testing.T) {
	orig, err := os.ReadFile("testdata/claude_settings.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// settings.json is a symlink into a dotfiles dir with a non-default mode.
	real := filepath.Join(dir, "dotfiles", "settings.json")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, orig, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(real, 0o640); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(dir, "home", ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, settings); err != nil {
		t.Fatal(err)
	}
	backups := filepath.Join(dir, "backups")
	bin := "/Users/x/.local/bin/baton"

	changed, err := InstallClaudeHooks(settings, bin, backups)
	if err != nil || !changed {
		t.Fatalf("install = %v, %v", changed, err)
	}
	changed, err = InstallClaudeHooks(settings, bin, backups)
	if err != nil || changed {
		t.Fatalf("second install = %v, %v (want unchanged)", changed, err)
	}
	if target, err := os.Readlink(settings); err != nil || target != real {
		t.Fatalf("symlink replaced: %q %v", target, err)
	}
	if fi, err := os.Stat(real); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode not kept: %v %v", fi.Mode(), err)
	}
	hooks := readHooks(t, settings)
	for _, e := range HookEvents {
		if n := countBaton(hooks[e], bin, e); n != 1 {
			t.Errorf("%s: %d baton hooks, want 1", e, n)
		}
	}
	// Existing hooks are untouched and stay first.
	if g := hooks["SessionStart"]; len(g) != 3 || g[0].Hooks[0].Command != "/Users/x/.claude/hooks/cc-status-async.sh" ||
		!strings.Contains(g[1].Hooks[0].Command, "notes-tool hook-session-start") {
		t.Errorf("SessionStart groups = %+v", g)
	}
	if g := hooks["SubagentStop"]; len(g) != 1 {
		t.Errorf("SubagentStop changed: %+v", g)
	}
	st, err := ClaudeHooksStatus(settings)
	if err != nil || len(st.Missing) != 0 || len(st.Installed) != len(HookEvents) {
		t.Fatalf("status = %+v, %v", st, err)
	}
	ents, err := os.ReadDir(backups)
	if err != nil || len(ents) != 1 {
		t.Fatalf("backups = %v, %v (want exactly one, made by the changing install)", ents, err)
	}
	if b, _ := os.ReadFile(filepath.Join(backups, ents[0].Name())); !bytes.Equal(b, orig) {
		t.Error("backup is not the original file")
	}

	// A new binary path replaces the old entries instead of adding more.
	bin2 := "/opt/baton/bin/baton"
	if changed, err := InstallClaudeHooks(settings, bin2, backups); err != nil || !changed {
		t.Fatalf("install new bin = %v, %v", changed, err)
	}
	hooks = readHooks(t, settings)
	for _, e := range HookEvents {
		if countBaton(hooks[e], bin2, e) != 1 || countBaton(hooks[e], bin, e) != 0 {
			t.Errorf("%s after bin change: %+v", e, hooks[e])
		}
	}

	changed, err = UninstallClaudeHooks(settings, backups)
	if err != nil || !changed {
		t.Fatalf("uninstall = %v, %v", changed, err)
	}
	got, err := os.ReadFile(real)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, orig) {
		t.Fatalf("uninstall not byte-identical:\n--- got\n%s\n--- want\n%s", got, orig)
	}
	if changed, err := UninstallClaudeHooks(settings, backups); err != nil || changed {
		t.Fatalf("second uninstall = %v, %v", changed, err)
	}
	st, err = ClaudeHooksStatus(settings)
	if err != nil || len(st.Installed) != 0 || len(st.Missing) != len(HookEvents) {
		t.Fatalf("status after uninstall = %+v, %v", st, err)
	}
}

func TestInstallClaudeHooksEdgeCases(t *testing.T) {
	dir := t.TempDir()
	backups := filepath.Join(dir, "backups")

	// Missing file: created with only the hooks.
	missing := filepath.Join(dir, "a", ".claude", "settings.json")
	if changed, err := InstallClaudeHooks(missing, "/b/baton", backups); err != nil || !changed {
		t.Fatalf("install into missing = %v, %v", changed, err)
	}
	if hooks := readHooks(t, missing); countBaton(hooks["Stop"], "/b/baton", "Stop") != 1 {
		t.Fatalf("hooks = %+v", hooks)
	}

	// Invalid JSON: refused, file unchanged.
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"hooks": `), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallClaudeHooks(bad, "/b/baton", backups); err == nil {
		t.Fatal("invalid JSON accepted")
	}
	if b, _ := os.ReadFile(bad); string(b) != `{"hooks": ` {
		t.Fatalf("invalid file changed: %s", b)
	}

	// Paths with spaces are quoted for the shell.
	sp := filepath.Join(dir, "sp.json")
	if err := os.WriteFile(sp, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallClaudeHooks(sp, "/Users/x/my bin/baton", backups); err != nil {
		t.Fatal(err)
	}
	hooks := readHooks(t, sp)
	if c := hooks["Stop"][0].Hooks[0].Command; c != `'/Users/x/my bin/baton' hook Stop` {
		t.Fatalf("quoted command = %q", c)
	}
	if changed, err := UninstallClaudeHooks(sp, backups); err != nil || !changed {
		t.Fatalf("uninstall = %v, %v", changed, err)
	}
	if b, _ := os.ReadFile(sp); string(b) != "{}\n" {
		t.Fatalf("after uninstall = %q", b)
	}
}

func TestOrderedJSONRoundTrip(t *testing.T) {
	for _, in := range []string{
		"{}\n",
		"{\n  \"a\": [],\n  \"b\": {},\n  \"c\": [\n    1,\n    2.5e3,\n    \"\\u00e9 é\",\n    null,\n    true\n  ]\n}\n",
		"{\n\t\"a\": {\n\t\t\"b\": \"x\"\n\t}\n}",
	} {
		v, err := parseJSON([]byte(in))
		if err != nil {
			t.Fatalf("parse %q: %v", in, err)
		}
		if got := string(renderJSON(v, []byte(in))); got != in {
			t.Errorf("round trip:\n%q\n%q", got, in)
		}
	}
}
