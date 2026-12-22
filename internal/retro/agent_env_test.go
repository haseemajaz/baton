package retro

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testToken = "sk-ant-oat01-SECRETVALUE"

func envValue(env []string, name string) (string, bool) {
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); k == name {
			return v, true
		}
	}
	return "", false
}

func TestAgentEnv(t *testing.T) {
	base := []string{"PATH=/usr/bin", "HOME=/home/baton", "ANTHROPIC_API_KEY=other", "OPENAI_API_KEY=oa",
		"CLAUDE_CODE_OAUTH_TOKEN=stale", "BATON_API_TOKEN=bt", "CREDENTIALS_DIRECTORY=/run/creds"}
	tests := []struct {
		name      string
		token     func() (string, error)
		wantToken string
		wantEnv   []string // exactly these, in order, when set
		gone      []string
	}{
		{name: "own login keeps the inherited environment", token: nil, wantEnv: base},
		{name: "server role carries the token and no other secret",
			token:     func() (string, error) { return testToken, nil },
			wantToken: testToken,
			gone:      []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "BATON_API_TOKEN", "CREDENTIALS_DIRECTORY"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env, tok, err := agentEnv(base, tc.token)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantEnv != nil && !slices.Equal(env, tc.wantEnv) {
				t.Errorf("env = %v, want %v", env, tc.wantEnv)
			}
			if tok != tc.wantToken {
				t.Errorf("token = %q, want %q", tok, tc.wantToken)
			}
			if tc.wantToken != "" {
				if v, _ := envValue(env, "CLAUDE_CODE_OAUTH_TOKEN"); v != tc.wantToken {
					t.Errorf("CLAUDE_CODE_OAUTH_TOKEN = %q, want the credential's token (once)", v)
				}
				n := 0
				for _, kv := range env {
					if strings.HasPrefix(kv, "CLAUDE_CODE_OAUTH_TOKEN=") {
						n++
					}
				}
				if n != 1 {
					t.Errorf("%d CLAUDE_CODE_OAUTH_TOKEN entries, want 1", n)
				}
				if _, ok := envValue(env, "PATH"); !ok {
					t.Error("PATH was dropped")
				}
			}
			for _, g := range tc.gone {
				if _, ok := envValue(env, g); ok {
					t.Errorf("%s still in the environment", g)
				}
			}
		})
	}
}

func TestAgentEnvMissingCredential(t *testing.T) {
	for name, get := range map[string]func() (string, error){
		"error": func() (string, error) { return "", errors.New("not found") },
		"empty": func() (string, error) { return "", nil },
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := agentEnv(nil, get)
			if err == nil || !strings.Contains(err.Error(), "claude-token") || !strings.Contains(err.Error(), "baton connector set claude") {
				t.Errorf("err = %v, want one naming credential claude-token and how to set it", err)
			}
		})
	}
}

// fakeClaude puts a `claude` script on PATH that records its argv and the
// token variable, writes stdout/stderr as given and exits with code.
func fakeClaude(t *testing.T, stdout, stderr string, code int) (argvFile, tokFile string) {
	t.Helper()
	dir := t.TempDir()
	argvFile, tokFile = filepath.Join(dir, "argv"), filepath.Join(dir, "tok")
	for name, body := range map[string]string{"out": stdout, "err": stderr} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' \"$@\" > " + argvFile + "\nprintf '%s' \"$CLAUDE_CODE_OAUTH_TOKEN\" > " + tokFile +
		"\ncat " + filepath.Join(dir, "out") + "\ncat " + filepath.Join(dir, "err") + " >&2\nexit " + string(rune('0'+code)) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argvFile, tokFile
}

func TestNewAgentRuns(t *testing.T) {
	tests := []struct {
		name       string
		token      func() (string, error)
		stdout     string
		stderr     string
		code       int
		wantText   string
		wantErr    []string // substrings
		wantNoErr  []string // must not appear in the error
		wantTokEnv string
	}{
		{name: "own login: no token handed over", stdout: `{"result":"ok"}`, wantText: "ok"},
		{name: "server role: token in env only", token: func() (string, error) { return testToken, nil },
			stdout: `{"result":"ok"}`, wantText: "ok", wantTokEnv: testToken},
		{name: "exit 1 with empty stderr shows the JSON result",
			stdout: `{"is_error":true,"subtype":"success","result":"Invalid API key - Please run /login"}`, code: 1,
			wantErr: []string{"exit status 1", "success Invalid API key - Please run /login"}},
		{name: "exit 1 with plain text on stdout shows it", stdout: "Prompt is too long\n", code: 1,
			wantErr: []string{"exit status 1: Prompt is too long"}},
		{name: "JSON excerpt is truncated",
			stdout: `{"is_error":true,"subtype":"error_during_execution","result":"` + strings.Repeat("x", 500) + `"}`, code: 1,
			wantErr: []string{"error_during_execution xxx", "…"}},
		{name: "stderr wins when there is some", stdout: `{"result":"r"}`, stderr: "boom\n", code: 1,
			wantErr: []string{"exit status 1: boom"}},
		{name: "token never in the error", token: func() (string, error) { return testToken, nil },
			stdout: `{"is_error":true,"subtype":"x","result":"bad token ` + testToken + `"}`, code: 1,
			wantErr: []string{"bad token [redacted]"}, wantNoErr: []string{testToken}, wantTokEnv: testToken},
		{name: "token never in the stderr error", token: func() (string, error) { return testToken, nil },
			stderr: "auth " + testToken, code: 1, wantErr: []string{"auth [redacted]"}, wantNoErr: []string{testToken}, wantTokEnv: testToken},
		{name: "is_error with exit 0", stdout: `{"is_error":true,"subtype":"error_max_turns","result":"r"}`,
			wantText: "r", wantErr: []string{"error_max_turns r"}},
		{name: "server role without credential", token: func() (string, error) { return "", errors.New("missing") },
			wantErr: []string{"claude-token"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			argv, tokFile := fakeClaude(t, tc.stdout, tc.stderr, tc.code)
			text, err := NewAgent(tc.token)(context.Background(), "opus", "prompt")
			if text != tc.wantText {
				t.Errorf("text = %q, want %q", text, tc.wantText)
			}
			if len(tc.wantErr) == 0 && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, w := range tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), w) {
					t.Errorf("err = %v, want it to contain %q", err, w)
				}
			}
			for _, w := range tc.wantNoErr {
				if err != nil && strings.Contains(err.Error(), w) {
					t.Errorf("err %q contains %q", err, w)
				}
			}
			if a, rerr := os.ReadFile(argv); rerr == nil {
				if strings.Contains(string(a), testToken) {
					t.Errorf("token in argv: %s", a)
				}
			} else if tc.token == nil || tc.stdout != "" {
				t.Errorf("claude did not run: %v", rerr)
			}
			if b, rerr := os.ReadFile(tokFile); rerr == nil && string(b) != tc.wantTokEnv {
				t.Errorf("CLAUDE_CODE_OAUTH_TOKEN in claude's env = %q, want %q", b, tc.wantTokEnv)
			}
		})
	}
}
