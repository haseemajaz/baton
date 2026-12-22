package engines

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// script writes an executable shell script and returns its path.
func script(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func spec(t *testing.T) RunSpec {
	return RunSpec{RunID: "r-1-aa", Worktree: t.TempDir(), LogDir: t.TempDir(), Prompt: "do the task", Timeout: time.Minute,
		Env: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "CLAUDE_CODE_OAUTH_TOKEN=tok-claude", "OPENROUTER_API_KEY=or-inherited"}}
}

// envProbe is a script fragment that writes which secret variables are set
// (names only) to $0.env.
const envProbe = `for v in CLAUDE_CODE_OAUTH_TOKEN ANTHROPIC_AUTH_TOKEN ANTHROPIC_BASE_URL GEMINI_API_KEY OPENROUTER_API_KEY GOOGLE_GENAI_USE_GCA DEEPSEEK_API_KEY; do
  eval "x=\${$v+set}"; [ "$x" = set ] && echo $v >> "$0.env"
done
printf '%s\n' "$@" > "$0.args"
`

func readNames(t *testing.T, p string) []string {
	b, _ := os.ReadFile(p)
	return strings.Fields(string(b))
}

func TestGeminiRunner(t *testing.T) {
	fix, _ := filepath.Abs("testdata/gemini-stream.jsonl")
	bin := script(t, "gemini", envProbe+`cat "`+fix+`"`)
	s := spec(t)
	s.Model, s.EngineEnv = "gemini-3.1-pro-preview", []string{"GEMINI_API_KEY=gk"}
	res := GeminiRunner{Bin: bin}.Run(context.Background(), s)
	if res.Err != nil || res.Summary != "Added the flag and a test. Verified with go test ./..." {
		t.Fatalf("%+v", res)
	}
	if res.Usage == nil || res.Usage.Input != 11000 || res.Usage.Model != "gemini-3.1-pro-preview" {
		t.Fatalf("usage %+v", res.Usage)
	}
	// The key, and the pinned switch away from a Google login.
	if got := readNames(t, bin+".env"); strings.Join(got, ",") != "GEMINI_API_KEY,GOOGLE_GENAI_USE_GCA" {
		t.Fatalf("env names %v", got)
	}
	args := readNames(t, bin+".args")
	for _, want := range []string{"--approval-mode=yolo", "stream-json", "-m", "gemini-3.1-pro-preview"} {
		if !strings.Contains(strings.Join(args, " "), want) {
			t.Errorf("args %v lack %s", args, want)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(s.LogDir, "summary.md")); !strings.Contains(string(b), "Added the flag") {
		t.Fatalf("summary.md %q", b)
	}
}

func TestGeminiRunnerErrors(t *testing.T) {
	errFix, _ := filepath.Abs("testdata/gemini-error.jsonl")
	tests := []struct {
		name, body string
		is         error
		text       string
	}{
		{name: "auth exit 41", body: "echo 'Please set an Auth method in your settings.json' >&2; exit 41", is: ErrAuth},
		{name: "error result", body: `cat "` + errFix + `"`, text: "Quota exceeded"},
		{name: "turn limit exit", body: "exit 53", text: "turn limit"},
		{name: "no result", body: "echo hello", text: "no stream-json result"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := GeminiRunner{Bin: script(t, "gemini", tt.body)}.Run(context.Background(), spec(t))
			if res.Err == nil || (tt.is != nil && !errors.Is(res.Err, tt.is)) || !strings.Contains(res.Err.Error(), tt.text) {
				t.Fatalf("err %v", res.Err)
			}
		})
	}
}

func TestOpenCodeRunner(t *testing.T) {
	fix, _ := filepath.Abs("testdata/opencode-run.jsonl")
	bin := script(t, "opencode", envProbe+`cat > "$0.stdin"; cat "`+fix+`"`)
	s := spec(t)
	s.Model, s.EngineEnv = "openrouter/anthropic/claude-sonnet-5", []string{"OPENROUTER_API_KEY=or-connector"}
	res := OpenCodeRunner{Bin: bin}.Run(context.Background(), s)
	if res.Err != nil || res.USD < 0.0163 || res.Usage.Model != s.Model {
		t.Fatalf("%+v %+v", res, res.Usage)
	}
	if b, _ := os.ReadFile(bin + ".stdin"); string(b) != "do the task" {
		t.Fatalf("prompt on stdin %q", b)
	}
	if got := strings.Join(readNames(t, bin+".args"), " "); got != "run --format json --auto --pure -m openrouter/anthropic/claude-sonnet-5" {
		t.Fatalf("args %q", got)
	}
	if got := readNames(t, bin+".env"); strings.Join(got, ",") != "OPENROUTER_API_KEY" {
		t.Fatalf("env names %v", got)
	}
	errFix, _ := filepath.Abs("testdata/opencode-error.jsonl")
	res = OpenCodeRunner{Bin: script(t, "opencode", `cat "`+errFix+`"; exit 1`)}.Run(context.Background(), s)
	if res.Err == nil || !strings.Contains(res.Err.Error(), "No auth credentials found") {
		t.Fatalf("%v", res.Err)
	}
	if res := (OpenCodeRunner{Bin: bin}).Run(context.Background(), spec(t)); res.Err == nil {
		t.Fatal("no model accepted")
	}
}

func TestClaudeProfileNeverGetsTheToken(t *testing.T) {
	bin := script(t, "claude", envProbe+`echo '{"result":"done","is_error":false,"total_cost_usd":0.4,"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":2}}'`)
	s := spec(t)
	s.Profile, s.Model = ProfileDeepSeek, "deepseek-v4-pro"
	s.EngineEnv = []string{"ANTHROPIC_AUTH_TOKEN=ds", "ANTHROPIC_BASE_URL=https://api.deepseek.com/anthropic"}
	res := ClaudeRunner{Bin: bin, Token: func() (string, error) { return "tok-claude", nil }}.Run(context.Background(), s)
	if res.Err != nil || res.Usage == nil || res.Usage.Input != 10 || res.Usage.Model != "deepseek-v4-pro" {
		t.Fatalf("%+v", res)
	}
	if got := strings.Join(readNames(t, bin+".env"), ","); got != "ANTHROPIC_AUTH_TOKEN,ANTHROPIC_BASE_URL" {
		t.Fatalf("env names %q", got)
	}
	s.EngineEnv = nil
	if res := (ClaudeRunner{Bin: bin}).Run(context.Background(), s); res.Err == nil || !strings.Contains(res.Err.Error(), "baton connector set deepseek") {
		t.Fatalf("profile without key: %v", res.Err)
	}
}

func TestAntigravityRunnerUnderPTY(t *testing.T) {
	fix, _ := filepath.Abs("testdata/agy-stream.jsonl")
	// Answers only on a terminal, as agy is reported to need one.
	bin := script(t, "agy", envProbe+`[ -t 1 ] || { echo "not a tty" >&2; exit 3; }
cat "`+fix+`"`)
	s := spec(t)
	res := AntigravityRunner{Bin: bin}.Run(context.Background(), s)
	if res.Err != nil || res.Summary != "Fixed the parser and added a test. go test passes." {
		t.Fatalf("%+v", res)
	}
	args := strings.Join(readNames(t, bin+".args"), " ")
	if !strings.HasPrefix(args, "-p do the task --output-format stream-json --dangerously-skip-permissions --print-timeout 3600s") {
		t.Fatalf("args %q", args)
	}
	if b, _ := os.ReadFile(bin + ".env"); len(b) != 0 {
		t.Fatalf("secret vars reached agy: %s", b)
	}
	if res := (AntigravityRunner{Bin: bin, NoPTY: true}).Run(context.Background(), spec(t)); res.Err == nil {
		t.Fatal("pipes run passed the tty check")
	}
}

func TestAntigravityRunnerFailures(t *testing.T) {
	auth, _ := filepath.Abs("testdata/agy-auth.txt")
	tests := []struct {
		name, body string
		r          AntigravityRunner
		is         error
		text       string
	}{
		{name: "not logged in", body: `cat "` + auth + `"; exit 1`, is: ErrAuth, text: "agy login"},
		{name: "idle hang", body: "sleep 30", r: AntigravityRunner{Idle: 300 * time.Millisecond}, is: ErrIdle, text: "known to hang"},
		{name: "hard timeout", body: "while :; do echo tick; sleep 0.1; done", r: AntigravityRunner{Hard: 700 * time.Millisecond},
			is: context.DeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.r
			r.Bin = script(t, "agy", tt.body)
			start := time.Now()
			res := r.Run(context.Background(), spec(t))
			if res.Err == nil || !errors.Is(res.Err, tt.is) || !strings.Contains(res.Err.Error(), tt.text) {
				t.Fatalf("err %v", res.Err)
			}
			if time.Since(start) > 20*time.Second {
				t.Fatal("not killed in time")
			}
		})
	}
}

func TestProbeEngine(t *testing.T) {
	in, _ := Get(Gemini)
	p := ProbeEngine(context.Background(), in, "", func(string) (string, error) { return "", errors.New("no") }, nil)
	if p.Installed || !strings.Contains(p.Error, "not found") {
		t.Fatalf("%+v", p)
	}
	bin := script(t, "gemini", `echo "0.31.0"; echo extra`)
	p = ProbeEngine(context.Background(), in, bin, nil, nil)
	if !p.Installed || p.Version != "0.31.0" || p.Path != bin {
		t.Fatalf("%+v", p)
	}
	if !AgyLoggedIn(context.Background(), script(t, "agy", "exit 0"), nil) || AgyLoggedIn(context.Background(), script(t, "agy", "exit 1"), nil) {
		t.Fatal("agy login --status")
	}
}

func TestRegistry(t *testing.T) {
	for _, in := range All() {
		if in.ID == "" || in.Bin == "" || len(in.VersionArgs) == 0 {
			t.Errorf("incomplete %+v", in)
		}
		for _, p := range in.Profiles {
			if pr, ok := GetProfile(p); !ok || pr.Engine != in.ID || CredentialOf(pr.Connector) == "" {
				t.Errorf("profile %s of %s", p, in.ID)
			}
		}
	}
	if _, ok := For("unknown", nil).(ClaudeRunner); !ok {
		t.Fatal("unknown engine must stay Claude")
	}
	if BinFor(Antigravity, nil) != "agy" || BinFor(Antigravity, map[string]string{Antigravity: "/opt/agy"}) != "/opt/agy" {
		t.Fatal("BinFor")
	}
	if ExitMeaning(Gemini, 41) == "" || ExitMeaning("x", 1) != "" {
		t.Fatal("ExitMeaning")
	}
}
