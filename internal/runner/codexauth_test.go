package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"baton/internal/dispatch"
)

// loginA is the stored ChatGPT login of the tests; its access token is
// valid for 30 days, so no run refreshes it.
var loginA = testLogin("acc-1", "r1", time.Now().Add(30*24*time.Hour))

// testJWT is an unsigned JWT with these claims.
func testJWT(claims map[string]any) string {
	enc := base64.RawURLEncoding.EncodeToString
	payload, _ := json.Marshal(claims)
	return enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc(payload) + ".c2ln"
}

// testLogin is a ChatGPT Codex login of account whose access token expires
// at exp.
func testLogin(account, refresh string, exp time.Time) string {
	b, _ := json.Marshal(map[string]any{"OPENAI_API_KEY": nil, "last_refresh": time.Now().UTC().Format(time.RFC3339), "tokens": map[string]string{
		"id_token":      testJWT(map[string]any{"email": "t@example.invalid", "https://api.openai.com/auth": map[string]string{"chatgpt_account_id": account}}),
		"access_token":  testJWT(map[string]any{"exp": exp.Unix(), "n": refresh}),
		"refresh_token": refresh, "account_id": account}})
	return string(b)
}

// withTokens is login with some tokens fields replaced.
func withTokens(t *testing.T, login string, set map[string]string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(login), &m); err != nil {
		t.Fatal(err)
	}
	for k, v := range set {
		m["tokens"].(map[string]any)[k] = v
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func tokenField(t *testing.T, login []byte, field string) string {
	t.Helper()
	var m struct {
		Tokens map[string]string `json:"tokens"`
	}
	if err := json.Unmarshal(login, &m); err != nil {
		t.Fatalf("%v: %s", err, login)
	}
	return m.Tokens[field]
}

func TestParseCodexLogin(t *testing.T) {
	for _, tc := range []struct {
		name, body, kind string
	}{
		{"chatgpt login", loginA, codexChatGPT},
		{"api key", `{"OPENAI_API_KEY":"sk-test"}`, codexAPIKey},
		{"not JSON", `sk-ant-oat01-not-json`, ""},
		{"JSON array", `[1,2]`, ""},
		{"no refresh token", `{"tokens":{"access_token":"a"}}`, ""},
		{"tokens not an object", `{"tokens":"x"}`, ""},
		{"empty object", `{}`, ""},
		{"null key only", `{"OPENAI_API_KEY":null}`, ""},
		{"oversized", `{"OPENAI_API_KEY":"` + strings.Repeat("k", maxCodexAuth) + `"}`, ""},
	} {
		_, kind, err := parseCodexLogin([]byte(tc.body))
		if kind != tc.kind || (err == nil) != (tc.kind != "") {
			t.Errorf("%s: kind %q, err %v", tc.name, kind, err)
		}
	}
}

// A login is refreshed before a run when its access token would expire
// within the margin, or, without exp, when Codex would refresh it too.
func TestNeedsRefresh(t *testing.T) {
	now := time.Now()
	parse := func(s string) codexLogin {
		l, _, err := parseCodexLogin([]byte(s))
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	noExp := func(last string) string {
		return `{"last_refresh":"` + last + `","tokens":{"access_token":"opaque","refresh_token":"r1","account_id":"acc-1"}}`
	}
	for _, tc := range []struct {
		name  string
		login string
		want  bool
	}{
		{"valid for 30 days", loginA, false},
		{"expires within the margin", testLogin("acc-1", "r1", now.Add(30*time.Minute)), true},
		{"expired", testLogin("acc-1", "r1", now.Add(-time.Minute)), true},
		{"valid just past the margin", testLogin("acc-1", "r1", now.Add(time.Hour+time.Minute)), false},
		{"no exp, refreshed 9 days ago", noExp(now.Add(-9 * 24 * time.Hour).UTC().Format(time.RFC3339)), true},
		{"no exp, refreshed yesterday", noExp(now.Add(-24 * time.Hour).UTC().Format(time.RFC3339)), false},
		{"no exp, no last_refresh", noExp(""), false},
	} {
		if got := needsRefresh(parse(tc.login), now, time.Hour); got != tc.want {
			t.Errorf("%s: needsRefresh = %v", tc.name, got)
		}
	}
}

// A run gets the login without its refresh token, everything else kept.
func TestRunCopyHasNoRefreshToken(t *testing.T) {
	got, err := runCopy([]byte(loginA))
	if err != nil {
		t.Fatal(err)
	}
	if tokenField(t, got, "refresh_token") != "" || strings.Contains(string(got), `"r1"`) {
		t.Fatalf("refresh token in the run's copy: %s", got)
	}
	for _, f := range []string{"access_token", "id_token", "account_id"} {
		if tokenField(t, got, f) != tokenField(t, []byte(loginA), f) {
			t.Fatalf("%s changed: %s", f, got)
		}
	}
	if !strings.Contains(string(got), `"last_refresh"`) {
		t.Fatalf("last_refresh dropped: %s", got)
	}
	key := `{"OPENAI_API_KEY":"sk-test"}`
	if got, err := runCopy([]byte(key)); err != nil || string(got) != key {
		t.Fatalf("api key login: %s %v", got, err)
	}
}

// The export never carries the run's Codex login, and the runner refuses
// one in an export.
func TestExportNeverCarriesTheLogin(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r-1-aaaaaa")
	mustMkdir(t, filepath.Join(dir, "home", ".codex", "sessions"))
	mustWrite(t, filepath.Join(dir, "home", ".codex", "auth.json"), loginA)
	mustWrite(t, filepath.Join(dir, "home", ".codex", "sessions", "s.jsonl"), "{}\n")
	var buf bytes.Buffer
	if err := exportRun(dir, &buf); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&buf)
	var names []string
	for h, err := tr.Next(); err == nil; h, err = tr.Next() {
		names = append(names, h.Name)
	}
	if strings.Join(names, ",") != "codex/s.jsonl" {
		t.Fatalf("exported %v", names)
	}
	buf.Reset()
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "codex-auth.json", Typeflag: tar.TypeReg, Size: int64(len(loginA)), Mode: 0o600})
	_, _ = tw.Write([]byte(loginA))
	_ = tw.Close()
	if _, err := importExport(&buf, t.TempDir()); err == nil {
		t.Fatal("a login in the export was accepted")
	}
}

// Whatever a Codex run leaves in its auth.json is never read or stored:
// not even the login the run got with only its refresh and access tokens
// replaced (an agent's own account behind the same account fields). The
// run's copy holds no refresh token.
func TestCodexRunNeverStoresTheRunsLogin(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "claude-token")
	mustWrite(t, secret, "sk-ant-secret")
	sameButTokens := withTokens(t, loginA, map[string]string{"refresh_token": "r-agent", "access_token": testJWT(map[string]any{"exp": 1})})
	for _, tc := range []struct{ name, script string }{
		{"refresh and access token replaced", `printf '%s' '` + sameButTokens + `' > "$HOME/.codex/auth.json"`},
		{"another account", `printf '%s' '` + testLogin("acc-2", "r9", time.Now().Add(time.Hour)) + `' > "$HOME/.codex/auth.json"`},
		{"garbage", `echo garbage > "$HOME/.codex/auth.json"`},
		{"symlink", `rm "$HOME/.codex/auth.json" && ln -s "` + secret + `" "$HOME/.codex/auth.json"`},
		{"removed", `rm "$HOME/.codex/auth.json"`},
		{"unchanged", `true`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := filepath.Join(t.TempDir(), "codex-auth.json")
			mustWrite(t, auth, loginA)
			if err := os.Chmod(auth, 0o600); err != nil {
				t.Fatal(err)
			}
			before, _ := os.Stat(auth)
			script := "#!/bin/sh\ncat >/dev/null\ncat \"$HOME/.codex/auth.json\" > \"@OUT@/auth-seen\"\n" + tc.script + "\n"
			h := newHarnessWith(t, os.Getuid(), script, func(s *Server) { s.CodexBin, s.CodexAuth = s.ClaudeBin, auth })
			req := h.request("r-1-c0de0a")
			req.Tool, req.SessionID, req.ClaudeToken = dispatch.ToolCodex, "", ""
			if _, err := h.cl.Run(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(auth)
			after, _ := os.Lstat(auth)
			if err != nil || string(b) != loginA || !os.SameFile(before, after) {
				t.Fatalf("stored login changed: %q, %v", b, err)
			}
			if ents, _ := os.ReadDir(filepath.Dir(auth)); len(ents) != 1 {
				t.Fatalf("files next to the login: %v", ents)
			}
			seen, err := os.ReadFile(filepath.Join(h.out, "auth-seen"))
			if err != nil || tokenField(t, seen, "refresh_token") != "" || tokenField(t, seen, "access_token") != tokenField(t, []byte(loginA), "access_token") {
				t.Fatalf("the run's copy: %s, %v", seen, err)
			}
		})
	}
}

// fakeCodex is a `codex app-server` that answers the runner's requests;
// mode: ok (writes newLogin to $CODEX_HOME/auth.json), unchanged, error
// (an error answer). It records its CODEX_HOME, HOME and cwd in mark.
func fakeCodex(t *testing.T, mode, newLogin, mark string) string {
	t.Helper()
	dir := t.TempDir()
	nl := filepath.Join(dir, "new-login.json")
	mustWrite(t, nl, newLogin)
	p := filepath.Join(dir, "codex")
	answer := `{"id":1,"result":{"account":null,"requiresOpenaiAuth":true}}`
	if mode == "error" {
		answer = `{"id":1,"error":{"code":-32600,"message":"refused"}}`
	}
	script := `#!/bin/sh
[ "$1" = app-server ] || exit 3
echo "$CODEX_HOME|$HOME|$PWD" > "` + mark + `"
read -r a; read -r b; read -r c
[ "` + mode + `" = ok ] && cp "` + nl + `" "$CODEX_HOME/auth.json"
printf '%s\n' '{"id":0,"result":{}}' '{"method":"account/updated","params":{}}' '` + answer + `'
cat >/dev/null
`
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// Before a Codex run the runner refreshes the stored login itself when its
// access token would expire before the run can end, with Codex in a
// private CODEX_HOME, and stores the result only when it is a new login of
// the same account.
func TestCodexLoginForRunRefreshes(t *testing.T) {
	now := time.Now()
	fresh := testLogin("acc-1", "r2", now.Add(10*24*time.Hour))
	for _, tc := range []struct {
		name, stored, mode, newLogin string
		timeout                      time.Duration
		called                       bool
		wantStored                   string // "" = stored unchanged
		wantErr                      string
	}{
		{"not due", loginA, "ok", fresh, 0, false, "", ""},
		{"due, refreshed", testLogin("acc-1", "r1", now.Add(10*time.Minute)), "ok", fresh, 0, true, fresh, ""},
		{"due by the run's timeout", testLogin("acc-1", "r1", now.Add(3*time.Hour)), "ok", fresh, 4 * time.Hour, true, fresh, ""},
		{"refused, token still valid", testLogin("acc-1", "r1", now.Add(10*time.Minute)), "unchanged", fresh, 0, true, "", ""},
		{"refused, token expired", testLogin("acc-1", "r1", now.Add(-time.Minute)), "unchanged", fresh, 0, true, "", "log in again"},
		{"error answer, token expired", testLogin("acc-1", "r1", now.Add(-time.Minute)), "error", fresh, 0, true, "", "log in again"},
		{"another account", testLogin("acc-1", "r1", now.Add(-time.Minute)), "ok", testLogin("acc-2", "r2", now.Add(time.Hour)), 0, true, "", "log in again"},
		{"api key login", `{"OPENAI_API_KEY":"sk-test"}`, "ok", fresh, 0, false, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			auth := filepath.Join(state, "codex-auth.json")
			mustWrite(t, auth, tc.stored)
			mark := filepath.Join(t.TempDir(), "mark")
			var logs bytes.Buffer
			s := &Server{CodexAuth: auth, CodexBin: fakeCodex(t, tc.mode, tc.newLogin, mark), Path: "/usr/bin:/bin",
				Log: slog.New(slog.NewTextHandler(&logs, nil))}
			got, err := s.codexLoginForRun(context.Background(), tc.timeout)
			if (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			stored, _ := os.ReadFile(auth)
			want := tc.wantStored
			if want == "" {
				want = tc.stored
			}
			if string(stored) != want {
				t.Fatalf("stored %s, want %s", stored, want)
			}
			m, merr := os.ReadFile(mark)
			if (merr == nil) != tc.called {
				t.Fatalf("codex called: %v", merr == nil)
			}
			if tc.called {
				parts := strings.Split(strings.TrimSpace(string(m)), "|")
				if len(parts) != 3 || parts[0] != parts[1] || filepath.Dir(parts[0]) != state || !strings.HasPrefix(filepath.Base(parts[0]), ".codex-refresh-") {
					t.Fatalf("codex ran with CODEX_HOME|HOME|cwd %q", m)
				}
			}
			if ents, _ := os.ReadDir(state); len(ents) != 1 {
				t.Fatalf("left in the state dir: %v", ents)
			}
			if err != nil {
				return
			}
			if tokenField(t, got, "access_token") != tokenField(t, []byte(want), "access_token") || tokenField(t, got, "refresh_token") != "" {
				t.Fatalf("the run's copy %s", got)
			}
			if tc.name == "refused, token still valid" && !strings.Contains(logs.String(), "could not refresh the codex login") {
				t.Fatalf("no warning: %s", logs.String())
			}
		})
	}
}

// A refresh is bounded however Codex behaves: a shim whose child keeps
// stdout open (here even outside the process group) and never answers ends
// at the refresh timeout, and the login lock is free again.
func TestCodexRefreshIsBounded(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("perl not installed (it detaches the stdout-holding child)")
	}
	old := codexRefreshTimeout
	codexRefreshTimeout = time.Second
	t.Cleanup(func() { codexRefreshTimeout = old })
	pids := filepath.Join(t.TempDir(), "pids")
	codex := filepath.Join(t.TempDir(), "codex")
	mustWrite(t, codex, `#!/bin/sh
sleep 600 &
echo $! >> '`+pids+`'
perl -e 'use POSIX; POSIX::setsid(); open(my $f, ">>", $ARGV[0]); print $f "$$\n"; close $f; sleep 600' '`+pids+`' &
trap '' TERM
while :; do sleep 1; done
`)
	if err := os.Chmod(codex, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		b, _ := os.ReadFile(pids)
		for _, f := range strings.Fields(string(b)) {
			var pid int
			if _, err := fmt.Sscan(f, &pid); err == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	auth := filepath.Join(t.TempDir(), "codex-auth.json")
	expired := testLogin("acc-1", "r1", time.Now().Add(-time.Minute))
	mustWrite(t, auth, expired)
	s := &Server{CodexAuth: auth, CodexBin: codex, Path: "/usr/bin:/bin", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	start := time.Now()
	done := make(chan error, 1)
	go func() { _, err := s.codexLoginForRun(context.Background(), 0); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "log in again") {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the refresh did not end at its timeout")
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("took %v", d)
	}
	// The child in the process group is gone; the lock is free.
	b, _ := os.ReadFile(pids)
	if f := strings.Fields(string(b)); len(f) > 0 {
		var pid int
		_, _ = fmt.Sscan(f[0], &pid)
		time.Sleep(100 * time.Millisecond)
		if err := syscall.Kill(pid, 0); err == nil {
			t.Fatalf("child %d of the refresh still runs", pid)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.lockAuth(ctx); err != nil {
		t.Fatalf("login lock still held: %v", err)
	}
	s.unlockAuth()
}

// New tokens Codex wrote are kept even when its answer fails or the run is
// cancelled meanwhile (refresh tokens are single-use); a new access token
// alone counts as a refresh.
func TestCodexRefreshKeepsWrittenTokens(t *testing.T) {
	now := time.Now()
	fresh := testLogin("acc-1", "r2", now.Add(10*24*time.Hour))
	sameRefresh := testLogin("acc-1", "r1", now.Add(10*24*time.Hour))
	for _, tc := range []struct {
		name, script, newLogin string
		cancel                 bool
	}{
		{"error answer after writing", `cp "$NEW" "$CODEX_HOME/auth.json"; printf '%s\n' '{"id":0,"result":{}}' '{"id":1,"error":{"code":1,"message":"boom"}}'`, fresh, false},
		{"exit without answer after writing", `cp "$NEW" "$CODEX_HOME/auth.json"; exit 1`, fresh, false},
		{"run cancelled during the refresh", `sleep 1; cp "$NEW" "$CODEX_HOME/auth.json"; printf '%s\n' '{"id":0,"result":{}}' '{"id":1,"result":{}}'; cat >/dev/null`, fresh, true},
		{"new access token, same refresh token", `cp "$NEW" "$CODEX_HOME/auth.json"; printf '%s\n' '{"id":1,"result":{}}'; cat >/dev/null`, sameRefresh, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			nl := filepath.Join(dir, "new.json")
			mustWrite(t, nl, tc.newLogin)
			codex := filepath.Join(dir, "codex")
			mustWrite(t, codex, "#!/bin/sh\nNEW='"+nl+"'\nread -r a; read -r b; read -r c\n"+tc.script+"\n")
			if err := os.Chmod(codex, 0o755); err != nil {
				t.Fatal(err)
			}
			auth := filepath.Join(t.TempDir(), "codex-auth.json")
			mustWrite(t, auth, testLogin("acc-1", "r1", now.Add(10*time.Minute)))
			s := &Server{CodexAuth: auth, CodexBin: codex, Path: "/usr/bin:/bin", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				time.AfterFunc(200*time.Millisecond, cancel)
			}
			_, _ = s.codexLoginForRun(ctx, 0)
			if b, _ := os.ReadFile(auth); string(b) != tc.newLogin {
				t.Fatalf("stored %s, want the login Codex wrote", b)
			}
		})
	}
}

// Waiting for the login lock ends with the run's context.
func TestLockAuthRespectsContext(t *testing.T) {
	s := &Server{}
	if err := s.lockAuth(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := s.lockAuth(ctx); err == nil {
		t.Fatal("took a held lock")
	}
	if _, err := s.codexLoginForRun(ctx, 0); err == nil || !strings.Contains(err.Error(), "codex login") {
		t.Fatalf("err = %v", err)
	}
	s.unlockAuth()
}
