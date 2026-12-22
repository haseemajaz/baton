package agents

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSubagentModelInstallUninstall(t *testing.T) {
	for _, tc := range []struct {
		name, orig, afterInstall string
		changed                  bool
	}{
		{"no file", "", `{"env":{"CLAUDE_CODE_SUBAGENT_MODEL":"sonnet","BATON_SET_SUBAGENT_MODEL":"1"}}`, true},
		{"other env kept", `{"model":"opus","env":{"FOO":"1"}}`, `{"model":"opus","env":{"FOO":"1","CLAUDE_CODE_SUBAGENT_MODEL":"sonnet","BATON_SET_SUBAGENT_MODEL":"1"}}`, true},
		{"user value wins", `{"env":{"CLAUDE_CODE_SUBAGENT_MODEL":"haiku"}}`, `{"env":{"CLAUDE_CODE_SUBAGENT_MODEL":"haiku"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "settings.json")
			if tc.orig != "" {
				if err := os.WriteFile(p, []byte(tc.orig), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			changed, err := InstallSubagentModel(p, "sonnet", filepath.Join(dir, "bk"))
			if err != nil || changed != tc.changed {
				t.Fatalf("install changed=%v err=%v, want %v", changed, err, tc.changed)
			}
			if got := compact(t, p); got != tc.afterInstall {
				t.Fatalf("after install\n got %s\nwant %s", got, tc.afterInstall)
			}
			if again, _ := InstallSubagentModel(p, "sonnet", filepath.Join(dir, "bk")); again {
				t.Fatal("second install changed the file")
			}
			if _, err := UninstallSubagentModel(p, filepath.Join(dir, "bk")); err != nil {
				t.Fatal(err)
			}
			want := tc.orig
			if want == "" {
				want = "{}"
			}
			if got := compact(t, p); got != compactJSON(t, want) {
				t.Fatalf("after uninstall\n got %s\nwant %s", got, want)
			}
		})
	}
}

func TestSubagentModelStatus(t *testing.T) {
	p := filepath.Join(t.TempDir(), "settings.json")
	if m, by, err := SubagentModel(p); err != nil || m != "" || by {
		t.Fatalf("missing file = %q %v %v", m, by, err)
	}
	if _, err := InstallSubagentModel(p, "sonnet", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if m, by, err := SubagentModel(p); err != nil || m != "sonnet" || !by {
		t.Fatalf("after install = %q %v %v", m, by, err)
	}
}

func compact(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return compactJSON(t, string(b))
}

func compactJSON(t *testing.T, s string) string {
	t.Helper()
	v, err := parseJSON([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return string(renderCompact(v))
}
