package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/dispatch"
	"baton/internal/engines"
)

// Placeholders, not secrets.
const (
	testKey   = "TEST-KEY-not-a-secret-1"
	testToken = "TEST-TOKEN-not-a-secret"
)

func TestValidateEngine(t *testing.T) {
	base := dispatch.RemoteRequest{Tool: engines.Claude}
	tests := []struct {
		name string
		mod  func(r *dispatch.RemoteRequest)
		want string // "" = valid
	}{
		{"claude", func(*dispatch.RemoteRequest) {}, ""},
		{"claude with token", func(r *dispatch.RemoteRequest) { r.ClaudeToken = testToken }, ""},
		{"codex", func(r *dispatch.RemoteRequest) { r.Tool = engines.Codex }, ""},
		{"gemini with key", func(r *dispatch.RemoteRequest) {
			r.Tool, r.EngineEnv = engines.Gemini, []string{"GEMINI_API_KEY=" + testKey}
		}, ""},
		{"antigravity with key", func(r *dispatch.RemoteRequest) {
			r.Tool, r.EngineEnv = engines.Antigravity, []string{"GEMINI_API_KEY=" + testKey}
		}, ""},
		{"opencode", func(r *dispatch.RemoteRequest) {
			r.Tool, r.EngineEnv = engines.OpenCode, []string{"OPENROUTER_API_KEY=" + testKey, "OPENCODE_DISABLE_AUTOUPDATE=1"}
		}, ""},
		{"deepseek profile", func(r *dispatch.RemoteRequest) {
			r.Profile, r.EngineEnv = engines.ProfileDeepSeek, []string{"ANTHROPIC_BASE_URL=https://api.deepseek.com/anthropic", "ANTHROPIC_AUTH_TOKEN=" + testKey}
		}, ""},
		{"no tools for a report run", func(r *dispatch.RemoteRequest) { r.NoTools, r.ReportOnly = true, true }, ""},
		{"no tools without report only", func(r *dispatch.RemoteRequest) { r.NoTools = true }, "report run"},
		{"no tools on codex", func(r *dispatch.RemoteRequest) { r.Tool, r.NoTools, r.ReportOnly = engines.Codex, true, true }, "report run"},
		{"unknown tool", func(r *dispatch.RemoteRequest) { r.Tool = "sh" }, "unknown tool"},
		{"model like a flag", func(r *dispatch.RemoteRequest) { r.Model = "--dangerously-skip-permissions" }, "not a model id"},
		{"model with a space", func(r *dispatch.RemoteRequest) { r.Model = "a b" }, "not a model id"},
		{"negative price", func(r *dispatch.RemoteRequest) { r.Price = &engines.Price{In: -1} }, "bad price"},
		{"profile endpoint elsewhere", func(r *dispatch.RemoteRequest) {
			r.Profile, r.EngineEnv = engines.ProfileDeepSeek, []string{"ANTHROPIC_BASE_URL=https://evil.example/anthropic", "ANTHROPIC_AUTH_TOKEN=" + testKey}
		}, "must be the deepseek endpoint"},
		{"profile on codex", func(r *dispatch.RemoteRequest) { r.Tool, r.Profile = engines.Codex, engines.ProfileDeepSeek }, "does not run on"},
		{"unknown profile", func(r *dispatch.RemoteRequest) { r.Profile = "azure" }, "does not run on"},
		{"token with a profile", func(r *dispatch.RemoteRequest) { r.Profile, r.ClaudeToken = engines.ProfileOpenRouter, testToken }, "claude token"},
		{"token with codex", func(r *dispatch.RemoteRequest) { r.Tool, r.ClaudeToken = engines.Codex, testToken }, "claude token"},
		{"profile variable without the profile", func(r *dispatch.RemoteRequest) {
			r.EngineEnv = []string{"ANTHROPIC_AUTH_TOKEN=" + testKey}
		}, "not allowed"},
		{"another engine's key", func(r *dispatch.RemoteRequest) {
			r.Tool, r.EngineEnv = engines.Gemini, []string{"GEMINI_API_KEY=" + testKey, "OPENAI_API_KEY=" + testKey}
		}, "not allowed"},
		{"google login on the VM", func(r *dispatch.RemoteRequest) {
			r.Tool, r.EngineEnv = engines.Gemini, []string{"GOOGLE_GENAI_USE_GCA=true"}
		}, "not allowed"},
		{"gemini without key", func(r *dispatch.RemoteRequest) { r.Tool = engines.Gemini }, "needs GEMINI_API_KEY"},
		{"antigravity without key", func(r *dispatch.RemoteRequest) { r.Tool = engines.Antigravity }, "needs GEMINI_API_KEY"},
		{"newline in a value", func(r *dispatch.RemoteRequest) {
			r.Tool, r.EngineEnv = engines.Gemini, []string{"GEMINI_API_KEY=a\nLD_PRELOAD=/tmp/x"}
		}, "bad value"},
		{"no =", func(r *dispatch.RemoteRequest) { r.Tool, r.EngineEnv = engines.Gemini, []string{"GEMINI_API_KEY"} }, "not allowed"},
		{"too many", func(r *dispatch.RemoteRequest) {
			r.Tool = engines.OpenCode
			for range maxEngineEnv + 1 {
				r.EngineEnv = append(r.EngineEnv, "OPENCODE_DISABLE_AUTOUPDATE=1")
			}
		}, "too many"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := base
			tt.mod(&r)
			err := validateEngine(r)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestAgyRunWritesOnlyIntoAFreshHome(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r-1-a9a9a9")
	if err := os.MkdirAll(filepath.Join(dir, "home"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := helperOp(context.Background(), opAgy, dir, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "home", ".gemini", "antigravity-cli", "settings.json")
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	if b, _ := os.ReadFile(p); string(b) != agySettings {
		t.Fatalf("settings %q", b)
	}
	if err := agyRun(dir); err == nil {
		t.Fatal("wrote into an existing .gemini")
	}
	// A link where .gemini goes is not followed.
	dir2 := filepath.Join(t.TempDir(), "r-2-a9a9a9")
	target := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir2, "home"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir2, "home", ".gemini")); err != nil {
		t.Fatal(err)
	}
	if err := agyRun(dir2); err == nil {
		t.Fatal("followed a link")
	}
	if ents, _ := os.ReadDir(target); len(ents) != 0 {
		t.Fatalf("wrote through the link: %v", ents)
	}
}

func TestScrubSecrets(t *testing.T) {
	req := dispatch.RemoteRequest{ClaudeToken: testToken, EngineEnv: []string{"GEMINI_API_KEY=" + testKey, "OPENCODE_DISABLE_AUTOUPDATE=1", "ANTHROPIC_API_KEY="}}
	got := scrubSecrets("bad key "+testKey+" token "+testToken+" flag 1", req)
	if strings.Contains(got, testKey) || strings.Contains(got, testToken) || got != "bad key *** token *** flag 1" {
		t.Fatalf("%q", got)
	}
}

// An Antigravity run gets its Gemini key and settings, nothing of Claude's,
// and its usage comes back to Baton.
func TestAntigravityRunEndToEnd(t *testing.T) {
	agy := `#!/bin/sh
cat "$HOME/.gemini/antigravity-cli/settings.json" > "@OUT@/settings.txt"
for v in CLAUDE_CODE_OAUTH_TOKEN ANTHROPIC_AUTH_TOKEN GEMINI_API_KEY; do
  if [ -n "$(printenv $v)" ]; then echo "$v" >> "@OUT@/env-names.txt"; fi
done
echo "$@" > "@OUT@/args.txt"
echo hi > thing.txt
git add thing.txt && git commit -q -m "Add the thing" || exit 3
echo '{"event":"result","result":{"status":"SUCCESS","response":"Added the thing.","usage":{"input_tokens":2100,"output_tokens":90,"cached_tokens":600}}}'
`
	var out string
	h := newHarnessWith(t, os.Getuid(), agentCommit, func(s *Server) {
		dir := filepath.Dir(s.ClaudeBin)
		out = filepath.Join(filepath.Dir(dir), "seen")
		p := filepath.Join(dir, "agy")
		if err := os.WriteFile(p, []byte(strings.ReplaceAll(agy, "@OUT@", out)), 0o755); err != nil {
			t.Fatal(err)
		}
		s.EngineBins = map[string]string{engines.Antigravity: p}
		s.Agy = engines.AntigravityRunner{NoPTY: true}
	})
	req := h.request("r-1-a6a6a6")
	req.Tool, req.Model, req.SessionID, req.ClaudeToken = engines.Antigravity, "gemini-3.8-flash", "", ""
	req.EngineEnv = []string{"GEMINI_API_KEY=" + testKey}
	res, err := h.cl.Run(context.Background(), req)
	if err != nil || res.Error != "" {
		t.Fatalf("%+v %v", res, err)
	}
	if res.Usage == nil || res.Usage.Input == 0 || res.Usage.Output != 90 || res.Summary == "" {
		t.Fatalf("usage %+v summary %q", res.Usage, res.Summary)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "settings.txt")); string(b) != agySettings {
		t.Fatalf("settings %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "env-names.txt")); strings.TrimSpace(string(b)) != "GEMINI_API_KEY" {
		t.Fatalf("secret env the agent saw: %q", b)
	}
	args, _ := os.ReadFile(filepath.Join(out, "args.txt"))
	if strings.Contains(string(args), testKey) || !strings.Contains(string(args), "--model gemini-3.8-flash") {
		t.Fatalf("args %q", args)
	}
}

// A Claude profile run gets the provider's endpoint and key, never the
// Claude token.
func TestClaudeProfileRunGetsNoClaudeToken(t *testing.T) {
	script := `#!/bin/sh
for v in CLAUDE_CODE_OAUTH_TOKEN ANTHROPIC_AUTH_TOKEN ANTHROPIC_BASE_URL; do
  if [ -n "$(printenv $v)" ]; then echo "$v" >> "@OUT@/env-names.txt"; fi
done
printenv ANTHROPIC_BASE_URL > "@OUT@/base.txt"
printf '%s\n' "$@" > "@OUT@/args.txt"
cat "$HOME/.claude/settings.json" > "@OUT@/settings.txt"
echo hi > thing.txt
git add thing.txt && git commit -q -m "Add the thing" || exit 3
echo '{"result":"ok","is_error":false,"total_cost_usd":9.99,"modelUsage":{}}'
`
	h := newHarness(t, os.Getuid(), script)
	req := h.request("r-1-d5d5d5")
	req.ClaudeToken, req.Profile, req.Model = "", engines.ProfileDeepSeek, "deepseek-v4-pro"
	req.EngineEnv = []string{"ANTHROPIC_BASE_URL=https://api.deepseek.com/anthropic", "ANTHROPIC_AUTH_TOKEN=" + testKey}
	res, err := h.cl.Run(context.Background(), req)
	if err != nil || res.Error != "" {
		t.Fatalf("%+v %v", res, err)
	}
	names, _ := os.ReadFile(filepath.Join(h.out, "env-names.txt"))
	if got := strings.Fields(string(names)); strings.Join(got, ",") != "ANTHROPIC_AUTH_TOKEN,ANTHROPIC_BASE_URL" {
		t.Fatalf("secret env the agent saw: %v", got)
	}
	if b, _ := os.ReadFile(filepath.Join(h.out, "base.txt")); strings.TrimSpace(string(b)) != "https://api.deepseek.com/anthropic" {
		t.Fatalf("base url %q", b)
	}
	// Only the user settings the runner wrote; the endpoint pinned there too.
	args, _ := os.ReadFile(filepath.Join(h.out, "args.txt"))
	if !strings.Contains(string(args), "--setting-sources\nuser\n--strict-mcp-config\n") || !strings.Contains(string(args), `"ANTHROPIC_BASE_URL":"https://api.deepseek.com/anthropic"`) ||
		strings.Contains(string(args), testKey) {
		t.Fatalf("args:\n%s", args)
	}
	if b, _ := os.ReadFile(filepath.Join(h.out, "settings.txt")); string(b) != claudeSettings {
		t.Fatalf("user settings %q", b)
	}
	// The Claude token is refused with a profile before anything runs.
	req.RunID, req.ClaudeToken = "r-2-d5d5d5", testToken
	if _, err := h.cl.Run(context.Background(), req); err == nil || !strings.Contains(err.Error(), "claude token") {
		t.Fatalf("token with a profile: %v", err)
	}
}

func TestClaudeHomeIsFixed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "r-1-a9a9a9")
	if err := os.MkdirAll(filepath.Join(dir, "home"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := helperOp(context.Background(), opClaude, dir, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "home", ".claude", "settings.json")
	if b, err := os.ReadFile(p); err != nil || string(b) != claudeSettings {
		t.Fatalf("%q %v", b, err)
	}
	if err := claudeHome(dir); err == nil {
		t.Fatal("wrote into an existing .claude")
	}
	dir2 := filepath.Join(t.TempDir(), "r-2-a9a9a9")
	if err := os.MkdirAll(filepath.Join(dir2, "home"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(dir2, "home", ".claude")); err != nil {
		t.Fatal(err)
	}
	if err := claudeHome(dir2); err == nil {
		t.Fatal("followed a link")
	}
}
