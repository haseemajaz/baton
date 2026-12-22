package dispatch

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/engines"
	"baton/internal/projects"
)

func TestPromptContents(t *testing.T) {
	dir := t.TempDir()
	// A secret next to the project must never end up in the prompt.
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("API_TOKEN=supersecret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := PromptInput{
		Project:   projects.Project{Name: "alpha", Path: dir},
		Item:      backlog.Item{ID: "T-4", Title: "Add a README", Notes: []backlog.Note{{Key: "Context", Text: "keep it short"}, {Key: backlog.KeyFeedback, Text: "mention make check"}}, Body: []string{"Explain install and usage."}},
		Branch:    "baton/T-4-add-a-readme",
		Worktree:  "/data/worktrees/p1/T-4",
		BrainNote: "02_Projects/Alpha/Alpha.md",
		Tool:      "claude",
		Model:     "claude-sonnet-5-5",
	}
	p := BuildPrompt(in)
	for _, want := range []string{
		"T-4", "Add a README", "Context: keep it short", "Explain install and usage.",
		"mention make check", "02_Projects/Alpha/Alpha.md", "brain_read",
		"/data/worktrees/p1/T-4", "baton/T-4-add-a-readme", "Run the project's own checks", "Then run `baton-gate` (on your PATH)",
		"Never push", "BACKLOG.md", "Co-Authored-By: Claude Sonnet 5.5 <noreply@anthropic.com>", "summary",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(p, "supersecret") || strings.Contains(p, "API_TOKEN") {
		t.Fatal("prompt contains .env content")
	}
	in.BrainNote, in.Item.Notes = "", nil
	p = BuildPrompt(in)
	if strings.Contains(p, "brain_read") || strings.Contains(p, "Feedback") {
		t.Fatalf("prompt without note/feedback mentions them:\n%s", p)
	}
}

// TestPromptBrainFile: a run without the brain MCP (server role) is pointed
// at the note's file in the vault, read-only, instead of at brain_read.
func TestPromptBrainFile(t *testing.T) {
	in := PromptInput{
		Project:   projects.Project{Name: "alpha", Path: "/srv/baton/repos/alpha"},
		Item:      backlog.Item{ID: "T-4", Title: "Add a README"},
		Branch:    "baton/T-4-add-a-readme",
		Worktree:  "/srv/agent/work/r-1/repo",
		BrainNote: "02_Projects/Alpha/Alpha.md",
		BrainFile: "/srv/baton/vault/02_Projects/Alpha/Alpha.md",
		Tool:      "codex",
		Model:     "gpt-5.6",
	}
	p := BuildPrompt(in)
	for _, want := range []string{"## Project knowledge", "/srv/baton/vault/02_Projects/Alpha/Alpha.md", "no brain MCP", "never edit"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "brain_read") {
		t.Errorf("prompt sends a run without the brain MCP to brain_read:\n%s", p)
	}
	in.BrainNote, in.BrainFile = "", ""
	if p := BuildPrompt(in); strings.Contains(p, "Project knowledge") {
		t.Errorf("prompt without a note has a knowledge section:\n%s", p)
	}
}

// fakeBin writes an executable script named name into a temp dir on PATH.
func fakeBin(t *testing.T, name, script string) string {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return bin
}

func TestClaudeRunnerArgs(t *testing.T) {
	capture := t.TempDir()
	fakeBin(t, "claude", `printf '%s\n' "$@" > "`+capture+`/argv"
cat > "`+capture+`/stdin"
pwd > "`+capture+`/pwd"
echo "$GIT_CONFIG_VALUE_0" > "`+capture+`/env"
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"Changed X.\nVerified with go test.","total_cost_usd":1.5}'
`)
	wt := t.TempDir()
	var pid int
	spec := RunSpec{
		RunID: "r-1", Tool: "claude", Model: "claude-sonnet-5-5", Worktree: wt, Prompt: "do the thing",
		SessionID: "11111111-2222-4333-8444-555555555555", LogDir: filepath.Join(t.TempDir(), "r-1"),
		CapUSD: 3, Timeout: time.Minute, Env: append(os.Environ(), "GIT_CONFIG_VALUE_0=disabled://"),
		OnStart: func(p int) { pid = p },
	}
	res := ClaudeRunner{Bin: "claude"}.Run(context.Background(), spec)
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	if res.USD != 1.5 || res.Summary != "Changed X.\nVerified with go test." || pid == 0 {
		t.Fatalf("result = %+v pid %d", res, pid)
	}
	b, _ := os.ReadFile(filepath.Join(capture, "argv"))
	argv := strings.Split(strings.TrimSpace(string(b)), "\n")
	pairs := [][2]string{
		{"--permission-mode", "dontAsk"},
		{"--session-id", spec.SessionID},
		{"--max-budget-usd", "3.00"},
		{"--output-format", "stream-json"},
		{"--model", "claude-sonnet-5-5"},
	}
	for _, kv := range pairs {
		i := slices.Index(argv, kv[0])
		if i < 0 || i+1 >= len(argv) || argv[i+1] != kv[1] {
			t.Errorf("argv lacks %s %s: %q", kv[0], kv[1], argv)
		}
	}
	if !slices.Contains(argv, "-p") || slices.Contains(argv, "--bare") {
		t.Errorf("argv -p/--bare wrong: %q", argv)
	}
	if slices.Contains(argv, "bypassPermissions") {
		t.Errorf("argv still asks for bypassPermissions: %q", argv)
	}
	a := slices.Index(argv, "--allowedTools")
	i := slices.Index(argv, "--disallowedTools")
	if a < 0 || i < a {
		t.Fatalf("--allowedTools must come before --disallowedTools: %q", argv)
	}
	if !slices.Equal(argv[a+1:i], ClaudeAllowed) {
		t.Errorf("allowed = %q, want %q", argv[a+1:i], ClaudeAllowed)
	}
	for _, deny := range []string{"Bash(git push:*)", "Read(**/.env*)", "Read(**/*.pem)", "Read(**/*.key)", "Read(**/id_*)"} {
		if !slices.Contains(argv[i+1:], deny) {
			t.Errorf("not denied: %s in %q", deny, argv)
		}
	}
	if s, _ := os.ReadFile(filepath.Join(capture, "stdin")); string(s) != "do the thing" {
		t.Errorf("stdin = %q", s)
	}
	if s, _ := os.ReadFile(filepath.Join(capture, "pwd")); !strings.HasSuffix(strings.TrimSpace(string(s)), filepath.Base(wt)) {
		t.Errorf("pwd = %q, want %s", s, wt)
	}
	if s, _ := os.ReadFile(filepath.Join(capture, "env")); strings.TrimSpace(string(s)) != "disabled://" {
		t.Errorf("env not passed: %q", s)
	}
	if s, _ := os.ReadFile(filepath.Join(spec.LogDir, "agent.log")); !strings.Contains(string(s), "total_cost_usd") {
		t.Errorf("agent.log = %q", s)
	}
}

// TestClaudeRunnerDenials: permission_denials in the result (json) become
// Result.Denials: at most three, one line each, MCP tools left out (logged
// only), the lines not cut and credentials scrubbed (ClipDenial cuts, later).
func TestClaudeRunnerDenials(t *testing.T) {
	long := strings.Repeat("x", 300)
	fakeBin(t, "claude", `cat >/dev/null
cat <<'EOF'
{"type":"result","subtype":"success","is_error":false,"result":"stuck","total_cost_usd":0.1,"permission_denials":[{"tool_name":"mcp__brain__brain_remember","tool_input":{"path":"x"}},{"tool_name":"Bash","tool_use_id":"1","tool_input":{"command":"go test ./...\nmore"}},{"tool_name":"Write","tool_use_id":"2","tool_input":{"file_path":"/w/a.go","content":"c"}},{"tool_name":"Bash","tool_use_id":"3","tool_input":{"command":"`+long+`"}},{"tool_name":"Edit","tool_use_id":"4","tool_input":{"file_path":"/w/d.go"}}]}
EOF
`)
	res := ClaudeRunner{Bin: "claude"}.Run(context.Background(), RunSpec{Worktree: t.TempDir(), LogDir: t.TempDir(), Timeout: time.Minute})
	if res.Err != nil || len(res.Denials) != 3 {
		t.Fatalf("result = %+v", res)
	}
	if res.Denials[0] != "Bash: go test ./... more" || res.Denials[1] != "Write: /w/a.go" {
		t.Errorf("denials = %q", res.Denials)
	}
	if len(res.Denials[2]) != len("Bash: ")+300 {
		t.Errorf("the engine cut a denial: %d bytes", len(res.Denials[2]))
	}
	if c := engines.ClipDenial(res.Denials[2]); len(c) != 100 || !strings.HasSuffix(c, "...") {
		t.Errorf("clipped: %d %q", len(c), c)
	}
}

// TestDeniedScrubBeforeCut: a credential straddling the cut is scrubbed
// whole first; cutting first would leave its prefix in the Blocked note.
func TestDeniedScrubBeforeCut(t *testing.T) {
	const key = "sk-or-SECRETSECRETSECRET"
	cmd := strings.Repeat("x", engines.DenialWidth-len("Bash: ")-10) + key
	fakeBin(t, "claude", `cat >/dev/null
echo '{"type":"result","subtype":"success","is_error":false,"result":"stuck","permission_denials":[{"tool_name":"Bash","tool_input":{"command":"`+cmd+`"}}]}'
`)
	res := ClaudeRunner{Bin: "claude"}.Run(context.Background(), RunSpec{Worktree: t.TempDir(), LogDir: t.TempDir(), Timeout: time.Minute,
		Env: append(os.Environ(), "ANTHROPIC_API_KEY="+key)})
	if res.Err != nil || len(res.Denials) != 1 {
		t.Fatalf("result = %+v", res)
	}
	reason := DeniedReason(res.Denials)
	if strings.Contains(reason, "sk-or") || strings.Contains(reason, "SECRET") || !strings.Contains(reason, "***") {
		t.Fatalf("reason leaks the key: %q", reason)
	}
	// the wrong order would leak: cutting first leaves a prefix of the key
	if cut := engines.ClipDenial("Bash: " + cmd); !strings.Contains(cut, "sk-or") {
		t.Fatalf("the test does not straddle the cut: %q", cut)
	}
}

func TestDeniedReason(t *testing.T) {
	long := "Bash: " + strings.Repeat("y", 300)
	tests := []struct {
		name string
		in   []string
		want string
	}{
		{"none", nil, ""},
		{"mcp only", []string{"mcp__brain__brain_write: x"}, ""},
		{"mcp skipped", []string{"mcp__brain__x: y", "Bash: go test"}, "permission denied for Bash: go test"},
		{"cap and clip", []string{long, "a", "b", "c"}, "permission denied for " + engines.ClipDenial(long) + "; a; b"},
	}
	for _, tc := range tests {
		if got := DeniedReason(tc.in); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestClaudeRunnerNoDenials(t *testing.T) {
	fakeBin(t, "claude", `cat >/dev/null
echo '{"type":"result","subtype":"success","is_error":false,"result":"ok","permission_denials":[]}'
`)
	res := ClaudeRunner{Bin: "claude"}.Run(context.Background(), RunSpec{Worktree: t.TempDir(), LogDir: t.TempDir(), Timeout: time.Minute})
	if res.Err != nil || res.Denials != nil {
		t.Fatalf("result = %+v", res)
	}
}

func TestClaudeRunnerErrorKeepsCost(t *testing.T) {
	fakeBin(t, "claude", `cat >/dev/null
echo '{"type":"result","subtype":"error_max_budget_usd","is_error":true,"result":"","total_cost_usd":3.02}'
exit 1
`)
	res := ClaudeRunner{Bin: "claude"}.Run(context.Background(), RunSpec{Worktree: t.TempDir(), LogDir: t.TempDir(), Timeout: time.Minute})
	if res.Err == nil || res.USD != 3.02 || !strings.Contains(res.Err.Error(), "error_max_budget_usd") {
		t.Fatalf("result = %+v", res)
	}
}

func TestRunnerTimeoutKills(t *testing.T) {
	fakeBin(t, "claude", "sleep 30\n")
	start := time.Now()
	res := ClaudeRunner{Bin: "claude"}.Run(context.Background(), RunSpec{Worktree: t.TempDir(), LogDir: t.TempDir(), Timeout: 200 * time.Millisecond})
	if res.Err == nil || !strings.Contains(res.Err.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("err = %v", res.Err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("timeout took %v", time.Since(start))
	}
}

func TestCodexRunnerArgs(t *testing.T) {
	capture := t.TempDir()
	fakeBin(t, "codex", `printf '%s\n' "$@" > "`+capture+`/argv"
cat > "`+capture+`/stdin"
out=""
while [ $# -gt 0 ]; do if [ "$1" = "-o" ]; then out="$2"; fi; shift; done
printf 'Summary from codex\n' > "$out"
echo '{"type":"thread.started"}'
`)
	wt := t.TempDir()
	logDir := filepath.Join(t.TempDir(), "r-2")
	res := CodexRunner{Bin: "codex"}.Run(context.Background(), RunSpec{RunID: "r-2", Tool: "codex", Worktree: wt, Prompt: "task text", LogDir: logDir, Timeout: time.Minute})
	if res.Err != nil || res.USD != 0 || res.Summary != "Summary from codex" {
		t.Fatalf("result = %+v", res)
	}
	b, _ := os.ReadFile(filepath.Join(capture, "argv"))
	got := strings.Split(strings.TrimSpace(string(b)), "\n")
	want := []string{"exec", "-C", wt, "-s", "danger-full-access", "--json", "-o", filepath.Join(logDir, "summary.md"), "-"}
	if !slices.Equal(got, want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	if s, _ := os.ReadFile(filepath.Join(capture, "stdin")); string(s) != "task text" {
		t.Errorf("stdin = %q", s)
	}
}

func TestSlugAndTrailer(t *testing.T) {
	slugs := map[string]string{
		"Add a README to baton":  "add-a-readme-to-baton",
		"Fix: TLS pinning (v2)!": "fix-tls-pinning-v2",
		"Übersetzung prüfen":     "bersetzung-pr-fen",
		"   ":                    "item",
		"A very long title that goes on and on beyond forty characters": "a-very-long-title-that-goes-on-and-on-be",
	}
	for in, want := range slugs {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
	trailers := []struct{ tool, model, want string }{
		{"claude", "claude-opus-5-5", "Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>"},
		{"claude", "sonnet", "Co-Authored-By: Claude Sonnet <noreply@anthropic.com>"},
		{"claude", "", "Co-Authored-By: Claude <noreply@anthropic.com>"},
		{"codex", "", "Co-Authored-By: Codex <noreply@openai.com>"},
	}
	for _, tc := range trailers {
		if got := Trailer(tc.tool, tc.model); got != tc.want {
			t.Errorf("Trailer(%s, %s) = %q", tc.tool, tc.model, got)
		}
	}
}

// TestAgentEnv: agent processes never see the service's credentials
// directory or BATON_* secrets; only Claude gets the Claude token, and in the
// server role it comes from the credential store.
func TestAgentEnv(t *testing.T) {
	capture := t.TempDir()
	dump := `env > "` + capture + `/claude.env"
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"ok","total_cost_usd":0.1}'
`
	bin := fakeBin(t, "claude", dump)
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\nenv > \""+capture+"/codex.env\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	parent := append(os.Environ(), "CREDENTIALS_DIRECTORY=/run/credentials/baton.service",
		"BATON_FORGEJO_TOKEN=fj", "BATON_SECRET=s", "BATON_API_KEY=k", "BATON_PASSWORD=p",
		"CLAUDE_CODE_OAUTH_TOKEN=from-parent", "BATON_PS_FILES=a.ps1", "GIT_CONFIG_VALUE_0=disabled://")
	spec := func(tool string) RunSpec {
		return RunSpec{RunID: "r", Tool: tool, Worktree: t.TempDir(), Prompt: "p", SessionID: "s",
			LogDir: filepath.Join(t.TempDir(), "log"), CapUSD: 1, Timeout: time.Minute, Env: parent}
	}
	read := func(name string) []string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(capture, name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	noSecrets := func(tool string, env []string) {
		t.Helper()
		for _, kv := range env {
			k, _, _ := strings.Cut(kv, "=")
			if k == "CREDENTIALS_DIRECTORY" || k == "BATON_FORGEJO_TOKEN" || k == "BATON_SECRET" || k == "BATON_API_KEY" || k == "BATON_PASSWORD" {
				t.Errorf("%s env has %s", tool, k)
			}
		}
		if !slices.Contains(env, "BATON_PS_FILES=a.ps1") || !slices.Contains(env, "GIT_CONFIG_VALUE_0=disabled://") {
			t.Errorf("%s env lost non-secret entries", tool)
		}
	}
	tokens := func(env []string) []string {
		var out []string
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, "CLAUDE_CODE_OAUTH_TOKEN="); ok {
				out = append(out, v)
			}
		}
		return out
	}

	run := ServerRunner(func() (string, error) { return "from-store", nil })
	if res := run(ToolClaude).Run(context.Background(), spec(ToolClaude)); res.Err != nil {
		t.Fatal(res.Err)
	}
	env := read("claude.env")
	noSecrets("claude", env)
	if got := tokens(env); !slices.Equal(got, []string{"from-store"}) {
		t.Errorf("server claude token %v, want the credential store's only", got)
	}

	if res := run(ToolCodex).Run(context.Background(), spec(ToolCodex)); res.Err != nil {
		t.Fatal(res.Err)
	}
	env = read("codex.env")
	noSecrets("codex", env)
	if got := tokens(env); len(got) != 0 {
		t.Errorf("codex got a Claude token: %v", got)
	}

	// The local role keeps Claude's own login; secrets are still stripped.
	if res := (ClaudeRunner{Bin: "claude"}).Run(context.Background(), spec(ToolClaude)); res.Err != nil {
		t.Fatal(res.Err)
	}
	noSecrets("local claude", read("claude.env"))

	// A missing token fails the run before claude starts.
	_ = os.Remove(filepath.Join(capture, "claude.env"))
	failing := ServerRunner(func() (string, error) { return "", errors.New("credential not set") })
	if res := failing(ToolClaude).Run(context.Background(), spec(ToolClaude)); res.Err == nil || !strings.Contains(res.Err.Error(), "claude-token") {
		t.Fatalf("run without token: %v", res.Err)
	}
	if _, err := os.Stat(filepath.Join(capture, "claude.env")); err == nil {
		t.Fatal("claude started without a token")
	}
}

// Prepare sees the agent's command before it starts (the server role's
// runner puts it into the run's cgroup), after the process group is set.
func TestRunSpecPrepare(t *testing.T) {
	out := filepath.Join(t.TempDir(), "env.txt")
	fakeBin(t, "claude", `cat >/dev/null
printf %s "$PREPARED" > "`+out+`"
echo '{"type":"result","is_error":false,"result":"ok","total_cost_usd":0.1}'
`)
	called := 0
	res := ClaudeRunner{Bin: "claude"}.Run(context.Background(), RunSpec{Worktree: t.TempDir(), LogDir: t.TempDir(), Timeout: time.Minute,
		Prepare: func(cmd *exec.Cmd) {
			called++
			if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
				t.Error("Prepare ran before the process group was set")
			}
			cmd.Env = append(cmd.Env, "PREPARED=yes")
		}})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	if b, _ := os.ReadFile(out); called != 1 || string(b) != "yes" {
		t.Fatalf("prepare called %d times, agent saw %q", called, b)
	}
}
