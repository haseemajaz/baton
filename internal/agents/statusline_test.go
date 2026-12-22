package agents

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/planlimits"
)

const statusInput = `{"model":{"display_name":"Opus"},"rate_limits":{"five_hour":{"used_percentage":23.5,"resets_at":1800003600}}}`

func copySettings(t *testing.T, src string) (string, []byte) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p, b
}

// Install then uninstall gives back the original bytes, with or without a
// previous statusLine; a second install changes nothing.
func TestStatusLineInstallRestoresExactly(t *testing.T) {
	tests := []struct {
		name string
		src  string
	}{
		{"previous status line", filepath.Join("testdata", "claude_settings.json")},
		{"none before", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var path string
			var orig []byte
			if tt.src != "" {
				path, orig = copySettings(t, tt.src)
			} else {
				path = filepath.Join(t.TempDir(), "settings.json")
				orig = []byte("{\n  \"model\": \"opus\"\n}\n")
				if err := os.WriteFile(path, orig, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			data, backups := t.TempDir(), t.TempDir()
			changed, err := InstallClaudeStatusLine(path, "/opt/baton dir/baton", backups, data)
			if err != nil || !changed {
				t.Fatalf("install: %v, %v", changed, err)
			}
			if ok, err := ClaudeStatusLineInstalled(path); err != nil || !ok {
				t.Fatalf("installed = %v, %v", ok, err)
			}
			b, _ := os.ReadFile(path)
			if !strings.Contains(string(b), `"command": "'/opt/baton dir/baton' statusline"`) {
				t.Fatalf("settings after install:\n%s", b)
			}
			if tt.src != "" && !strings.Contains(string(b), `"padding": 0`) {
				t.Fatalf("padding lost:\n%s", b)
			}
			if changed, err := InstallClaudeStatusLine(path, "/opt/baton dir/baton", backups, data); err != nil || changed {
				t.Fatalf("second install: %v, %v", changed, err)
			}
			// A moved binary updates the command but keeps the saved previous value.
			if changed, err := InstallClaudeStatusLine(path, "/usr/local/bin/baton", backups, data); err != nil || !changed {
				t.Fatalf("rebind: %v, %v", changed, err)
			}
			wantPrev := ""
			if tt.src != "" {
				wantPrev = "echo é café – ok"
			}
			if got := PreviousStatusLineCommand(data); got != wantPrev {
				t.Fatalf("previous = %q, want %q", got, wantPrev)
			}
			if changed, err := UninstallClaudeStatusLine(path, backups, data); err != nil || !changed {
				t.Fatalf("uninstall: %v, %v", changed, err)
			}
			got, _ := os.ReadFile(path)
			if !bytes.Equal(got, orig) {
				t.Fatalf("not restored exactly:\n%s\nwant:\n%s", got, orig)
			}
			if _, err := os.Stat(StatusLinePrevPath(data)); !os.IsNotExist(err) {
				t.Fatalf("saved file left: %v", err)
			}
		})
	}
}

// A statusLine the owner changed after the install is left alone.
func TestStatusLineUninstallKeepsForeign(t *testing.T) {
	path, _ := copySettings(t, filepath.Join("testdata", "claude_settings.json"))
	data, backups := t.TempDir(), t.TempDir()
	if _, err := InstallClaudeStatusLine(path, "/bin/baton", backups, data); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	mine := strings.Replace(string(b), `"/bin/baton statusline"`, `"my-line"`, 1)
	if err := os.WriteFile(path, []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, err := UninstallClaudeStatusLine(path, backups, data); err != nil || changed {
		t.Fatalf("uninstall touched a foreign status line: %v, %v", changed, err)
	}
	if got, _ := os.ReadFile(path); string(got) != mine {
		t.Fatal("foreign status line changed")
	}
}

// `baton statusline` records the reading, then passes the previous line's
// output and exit code through with the same stdin.
func TestStatusLineRunPassThrough(t *testing.T) {
	data := t.TempDir()
	path, _ := copySettings(t, filepath.Join("testdata", "claude_settings.json"))
	// The previous command echoes its stdin's model and exits 3.
	b, _ := os.ReadFile(path)
	prevCmd := `read -r l; printf "prev:%s" "$l"; exit 3`
	withPrev := strings.Replace(string(b), `"echo \u00e9 caf\u00e9 – ok"`, `"`+strings.ReplaceAll(prevCmd, `"`, `\"`)+`"`, 1)
	if err := os.WriteFile(path, []byte(withPrev), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallClaudeStatusLine(path, "/bin/baton", t.TempDir(), data); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	sl := StatusLine{DataDir: data, Stdin: strings.NewReader(statusInput + "\n"), Stdout: &out, Stderr: &errb,
		Now: func() time.Time { return time.Unix(1_800_000_000, 0) }}
	if code := sl.Run(context.Background()); code != 3 {
		t.Fatalf("exit = %d (stderr %q)", code, errb.String())
	}
	if out.String() != "prev:"+statusInput {
		t.Fatalf("output = %q", out.String())
	}
	raw, err := os.ReadFile(planlimits.StatusFile(data))
	if err != nil || !strings.Contains(string(raw), `"used_pct":23.5`) {
		t.Fatalf("status file = %s, %v", raw, err)
	}
}

// Without a previous status line a short default line is printed; input
// without rate limits (API key) records nothing.
func TestStatusLineDefault(t *testing.T) {
	tests := []struct {
		name, in, want string
		recorded       bool
	}{
		{"with limits", statusInput, "Opus · 5h 24%\n", true},
		{"api key user", `{"model":{"display_name":"Sonnet"}}`, "Sonnet\n", false},
		{"garbage", `not json`, "baton\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := t.TempDir()
			var out bytes.Buffer
			sl := StatusLine{DataDir: data, Stdin: strings.NewReader(tt.in), Stdout: &out, Stderr: &out}
			if code := sl.Run(context.Background()); code != 0 || out.String() != tt.want {
				t.Fatalf("exit %d, output %q", code, out.String())
			}
			_, err := os.Stat(planlimits.StatusFile(data))
			if (err == nil) != tt.recorded {
				t.Fatalf("recorded = %v", err == nil)
			}
		})
	}
}
