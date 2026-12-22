package notify

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"baton/internal/config"
	"baton/internal/state"
)

// fakeOsascript puts an osascript on PATH that writes each argv element on its own line
// (NUL-separated) to the returned file instead of showing a notification.
func fakeOsascript(t *testing.T, exit int) string {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "argv")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\0' \"$a\"; done > '" + out + "'\nexit " + string(rune('0'+exit)) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "osascript"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return out
}

func argv(t *testing.T, file string) []string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
}

func TestNotifyEscapes(t *testing.T) {
	tests := []struct {
		name, title, body, want string
	}{
		{"plain", "Baton", "Review ready", `display notification "Review ready" with title "Baton"`},
		{"quotes and backslashes", `Say "hi"`, `C:\path "x" \" end`,
			`display notification "C:\\path \"x\" \\\" end" with title "Say \"hi\""`},
		{"newlines become spaces", "a\nb", "line1\r\nline2\tx",
			`display notification "line1 line2 x" with title "a b"`},
		{"injection attempt stays inside the string", "t", `" & do shell script "rm -rf ~" & "`,
			`display notification "\" & do shell script \"rm -rf ~\" & \"" with title "t"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out := fakeOsascript(t, 0)
			if err := Send(tc.title, tc.body); err != nil {
				t.Fatal(err)
			}
			got := argv(t, out)
			if len(got) != 2 || got[0] != "-e" || got[1] != tc.want {
				t.Errorf("argv = %q, want [-e %q]", got, tc.want)
			}
		})
	}
}

func TestNotifyCutsTo200(t *testing.T) {
	out := fakeOsascript(t, 0)
	long := strings.Repeat("é", 300)
	if err := Send(long, long); err != nil {
		t.Fatal(err)
	}
	got := argv(t, out)[1]
	want := `display notification "` + strings.Repeat("é", 200) + `" with title "` + strings.Repeat("é", 200) + `"`
	if got != want || !utf8.ValidString(got) {
		t.Errorf("not cut to 200 runes: %d bytes", len(got))
	}
}

func TestNotifyErrors(t *testing.T) {
	fakeOsascript(t, 1)
	if err := Send("t", "b"); err == nil {
		t.Error("failing osascript must return an error")
	}
	t.Setenv("PATH", t.TempDir())
	if err := Send("t", "b"); err == nil {
		t.Error("missing osascript must return an error")
	}
}

func TestEnabled(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	on := config.Default()
	off := config.Default()
	off.Dispatch.Notify = false
	if !Enabled(db, on) || Enabled(db, off) {
		t.Fatal("without a setting, config decides")
	}
	tests := []struct {
		value string
		cfg   config.Config
		want  bool
	}{
		{"false", on, false},
		{"0", on, false},
		{"true", off, true},
		{"1", off, true},
		{"garbage", on, true},
		{"garbage", off, false},
	}
	for _, tc := range tests {
		if _, err := db.Exec(`INSERT INTO settings (key, value) VALUES ('notify', ?)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value`, tc.value); err != nil {
			t.Fatal(err)
		}
		if got := Enabled(db, tc.cfg); got != tc.want {
			t.Errorf("setting %q, config notify=%v: Enabled = %v, want %v", tc.value, tc.cfg.Dispatch.Notify, got, tc.want)
		}
	}
}

// Without osascript Send says so with ErrNoNotifier. Off macOS, Desktop (what a local Baton uses)
// turns that into nothing to do; on macOS the missing tool stays an error.
func TestDesktopWithoutOsascript(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if err := Send("title", "body"); !errors.Is(err, ErrNoNotifier) {
		t.Fatalf("Send without osascript: %v", err)
	}
	defer func() { goos = runtime.GOOS }()
	for goosName, wantErr := range map[string]bool{"linux": false, "freebsd": false, "darwin": true} {
		goos = goosName
		err := Desktop("title", "body")
		sender := For(config.RoleLocal, nil).Send("title", "body")
		if (err != nil) != wantErr || (sender != nil) != wantErr {
			t.Errorf("%s: Desktop = %v, For(local) = %v, want error: %v", goosName, err, sender, wantErr)
		}
	}
	goos = "linux"
	fakeOsascript(t, 1)
	if err := Desktop("title", "body"); err == nil {
		t.Error("a failing osascript must still be an error")
	}
}
