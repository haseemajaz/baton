package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"baton/internal/alerts"
	"baton/internal/events"
	"baton/internal/notify"
)

// captureStderr runs f and returns what it wrote to os.Stderr.
func captureStderr(t *testing.T, f func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() { os.Stderr = old }()
	f()
	_ = w.Close()
	b, _ := io.ReadAll(r)
	return string(b)
}

func TestRunNotify(t *testing.T) {
	const token = "123:secret-token"
	tests := []struct {
		name     string
		msg      string
		stdin    string
		sendErr  error
		wantCode int
		wantSent string // text the sender got ("" = not called)
		wantErr  string // substring of stderr
		wantEv   string // event text ("" = no event)
	}{
		{name: "ok", msg: "  deploy is done  ", wantCode: 0, wantSent: "deploy is done", wantEv: "deploy is done"},
		{name: "newline kept", msg: "line one\nline two", wantCode: 0, wantSent: "line one\nline two", wantEv: "line one line two"},
		{name: "empty", msg: "", wantCode: 2, wantErr: "required"},
		{name: "blank", msg: " \n ", wantCode: 2, wantErr: "required"},
		{name: "exactly the limit", msg: strings.Repeat("ž", 500), wantCode: 0, wantSent: strings.Repeat("ž", 500), wantEv: strings.Repeat("ž", 80)},
		{name: "too long", msg: strings.Repeat("a", 501), wantCode: 2, wantErr: "longer than 500"},
		{name: "control character", msg: "a\x1b[31mb", wantCode: 2, wantErr: "control character"},
		{name: "tab refused", msg: "a\tb", wantCode: 2, wantErr: "control character"},
		{name: "invalid utf-8", msg: "a\xffb", wantCode: 2, wantErr: "UTF-8"},
		{name: "stdin", msg: "-", stdin: "from stdin\n", wantCode: 0, wantSent: "from stdin", wantEv: "from stdin"},
		{name: "empty stdin", msg: "-", stdin: "", wantCode: 2, wantErr: "required"},
		{name: "stdin too long", msg: "-", stdin: strings.Repeat("a", 5000), wantCode: 2, wantErr: "longer than 500"},
		{name: "send failure", msg: "hi", sendErr: errors.New("telegram: status 401 for " + token), wantCode: 1, wantSent: "hi", wantErr: "not sent: telegram: status 401 for ***"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := opsEnv(t)
			var got []string
			wired := 0
			wire := func() (notifyWiring, error) {
				wired++
				return notifyWiring{
					Secrets: []string{token},
					DB:      e.db,
					Send: notify.SenderFunc(func(title, body string) error {
						if title != "" {
							t.Errorf("title = %q, want none", title)
						}
						got = append(got, body)
						return tc.sendErr
					}),
				}, nil
			}
			var out bytes.Buffer
			var code int
			stderr := captureStderr(t, func() { code = runNotify(tc.msg, strings.NewReader(tc.stdin), wire, &out) })
			if code != tc.wantCode {
				t.Fatalf("exit %d, want %d (stderr %q)", code, tc.wantCode, stderr)
			}
			if tc.wantErr != "" && !strings.Contains(stderr, tc.wantErr) {
				t.Errorf("stderr %q lacks %q", stderr, tc.wantErr)
			}
			if tc.wantSent == "" {
				if len(got) != 0 || wired != 0 {
					t.Errorf("sent %q, wired %d for refused input", got, wired)
				}
			} else if len(got) != 1 || got[0] != tc.wantSent {
				t.Errorf("sent %q, want %q", got, tc.wantSent)
			}
			if strings.Contains(out.String()+stderr, token) {
				t.Errorf("token in output: %q %q", out.String(), stderr)
			}
			if code == 0 && strings.TrimSpace(out.String()) != "sent" {
				t.Errorf("stdout %q", out.String())
			}
			evs, _ := events.List(e.db, time.Time{}, 0)
			if tc.wantEv == "" {
				if len(evs) != 0 {
					t.Errorf("events = %+v, want none", evs)
				}
			} else if len(evs) != 1 || evs[0].Kind != "notify" || evs[0].Text != tc.wantEv {
				t.Errorf("events = %+v, want one notify %q", evs, tc.wantEv)
			}
			if act, _ := alerts.Active(e.db); len(act) != 0 {
				t.Errorf("notify raised an alert: %+v", act)
			}
		})
	}
}

func TestNotifyEventKeepsFirst80Characters(t *testing.T) {
	e := opsEnv(t)
	wire := func() (notifyWiring, error) {
		return notifyWiring{DB: e.db, Send: notify.SenderFunc(func(_, _ string) error { return nil })}, nil
	}
	text := strings.Repeat("0123456789", 20)
	if code := runNotify(text, nil, wire, io.Discard); code != 0 {
		t.Fatalf("exit %d", code)
	}
	evs, _ := events.List(e.db, time.Time{}, 0)
	if len(evs) != 1 || evs[0].Text != text[:80] {
		t.Fatalf("events = %+v", evs)
	}
}

func TestNotifyRegisteredAndUsage(t *testing.T) {
	if _, ok := commands["notify"]; !ok {
		t.Fatal("notify is not registered")
	}
	var code int
	captureStderr(t, func() { code = cmdNotify([]string{"--message", "x", "extra"}, io.Discard) })
	if code != 2 {
		t.Errorf("stray argument: exit %d, want 2", code)
	}
	captureStderr(t, func() { code = cmdNotify([]string{"--bogus"}, io.Discard) })
	if code != 2 {
		t.Errorf("unknown flag: exit %d, want 2", code)
	}
	captureStderr(t, func() { code = cmdNotify(nil, io.Discard) })
	if code != 2 {
		t.Errorf("no message: exit %d, want 2", code)
	}
}
