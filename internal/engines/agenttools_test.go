package engines

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// testToolsToken has the shape of a real token (64 hex characters) without looking like one.
var testToolsToken = strings.Repeat("0a", 32)

func toolsSpec() RunSpec {
	return RunSpec{SessionID: "sid", CapUSD: 1, UserSettingsOnly: true,
		AgentTools: &AgentTools{URL: "http://127.0.0.1:7423/mcp", Token: testToolsToken, Names: []string{"brain_search", "backlog_add"}}}
}

// TestClaudeArgsAgentTools: a run with agent tools gets Baton's server as inline --mcp-config (only it:
// --strict-mcp-config), the token only as ${BATON_MCP_TOKEN}, and exactly the granted tools allowed.
func TestClaudeArgsAgentTools(t *testing.T) {
	got := ClaudeRunner{}.Args(toolsSpec())
	if strings.Contains(strings.Join(got, " "), testToolsToken) {
		t.Fatalf("argv carries the token: %q", got)
	}
	if !slices.Contains(got, "--strict-mcp-config") {
		t.Fatalf("argv lacks --strict-mcp-config: %q", got)
	}
	i := slices.Index(got, "--mcp-config")
	if i < 0 {
		t.Fatalf("argv lacks --mcp-config: %q", got)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Type    string            `json:"type"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(got[i+1]), &cfg); err != nil {
		t.Fatalf("--mcp-config is not JSON: %v", err)
	}
	srv, ok := cfg.MCPServers[AgentToolsServer]
	if len(cfg.MCPServers) != 1 || !ok || srv.Type != "http" || srv.URL != "http://127.0.0.1:7423/mcp" ||
		srv.Headers["Authorization"] != "Bearer ${"+AgentToolsTokenEnv+"}" {
		t.Fatalf("mcp config = %+v", cfg)
	}
	a, d := slices.Index(got, "--allowedTools"), slices.Index(got, "--disallowedTools")
	allowed := got[a+1 : d]
	for _, n := range []string{"mcp__batonrun__brain_search", "mcp__batonrun__backlog_add"} {
		if !slices.Contains(allowed, n) {
			t.Errorf("allowed tools lack %s: %q", n, allowed)
		}
	}
	if slices.Contains(allowed, "mcp__batonrun__decision_propose") {
		t.Errorf("a tool that was not granted is allowed: %q", allowed)
	}
}

// TestClaudeArgsNoAgentTools: without a grant nothing about Baton's server is on argv, and a no-tools run
// never gets it even when a grant is set.
func TestClaudeArgsNoAgentTools(t *testing.T) {
	s := toolsSpec()
	s.AgentTools = nil
	if plain := (ClaudeRunner{}).Args(s); slices.Contains(plain, "--mcp-config") {
		t.Fatalf("argv has --mcp-config without a grant: %q", plain)
	}
	s = toolsSpec()
	s.NoTools = true
	got := ClaudeRunner{}.Args(s)
	if slices.Contains(got, "--mcp-config") || strings.Contains(strings.Join(got, " "), "batonrun") {
		t.Fatalf("a no-tools run gets agent tools: %q", got)
	}
}

// TestCodexArgsAgentTools: Codex gets the server through -c overrides naming the token variable, never
// the token, and only the granted tools.
func TestCodexArgsAgentTools(t *testing.T) {
	s := toolsSpec()
	s.Worktree = "/w"
	got := CodexRunner{}.Args(s)
	joined := strings.Join(got, " ")
	if strings.Contains(joined, testToolsToken) {
		t.Fatalf("argv carries the token: %q", got)
	}
	for _, want := range []string{
		`mcp_servers.batonrun.url="http://127.0.0.1:7423/mcp"`,
		`mcp_servers.batonrun.bearer_token_env_var="BATON_MCP_TOKEN"`,
		`mcp_servers.batonrun.enabled_tools=["brain_search","backlog_add"]`,
	} {
		i := slices.Index(got, want)
		if i < 1 || got[i-1] != "-c" {
			t.Errorf("argv lacks -c %s: %q", want, got)
		}
	}
	if got[len(got)-1] != "-" {
		t.Errorf("prompt marker not last: %q", got)
	}
	s.AgentTools = nil
	if plain := (CodexRunner{}).Args(s); strings.Contains(strings.Join(plain, " "), "batonrun") {
		t.Errorf("argv names the server without a grant: %q", got)
	}
}

// TestAgentToolsEnv: the token reaches the agent only as BATON_MCP_TOKEN, replacing any inherited value.
func TestAgentToolsEnv(t *testing.T) {
	s := toolsSpec()
	env := withAgentTools([]string{"PATH=/bin", AgentToolsTokenEnv + "=stale"}, s)
	if !slices.Contains(env, AgentToolsTokenEnv+"="+testToolsToken) || slices.Contains(env, AgentToolsTokenEnv+"=stale") {
		t.Fatalf("env = %q", env)
	}
	s.AgentTools = nil
	if env := withAgentTools([]string{"PATH=/bin", AgentToolsTokenEnv + "=stale"}, s); slices.ContainsFunc(env, func(kv string) bool {
		return strings.HasPrefix(kv, AgentToolsTokenEnv+"=")
	}) {
		t.Fatalf("an inherited token survives without a grant: %q", env)
	}
}

// The started agent process itself gets the run's tools token and no other BATON_* secret; a run without
// a grant gets none, not even an inherited one.
func TestAgentProcessGetsItsToolsToken(t *testing.T) {
	for name, run := range map[string]func(bin string, s RunSpec) Result{
		"claude": func(bin string, s RunSpec) Result { return ClaudeRunner{Bin: bin}.Run(t.Context(), s) },
		"codex":  func(bin string, s RunSpec) Result { return CodexRunner{Bin: bin}.Run(t.Context(), s) },
		// An engine without the tools never gets the token, whatever the spec says.
		"gemini": func(bin string, s RunSpec) Result { return GeminiRunner{Bin: bin}.Run(t.Context(), s) },
	} {
		for _, granted := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s granted=%v", name, granted), func(t *testing.T) {
				dir := t.TempDir()
				seen := filepath.Join(dir, "env")
				bin := script(t, name, `env | grep '^BATON_' > "`+seen+`"; cat > /dev/null`+"\n")
				s := toolsSpec()
				s.Worktree, s.LogDir, s.Timeout = dir, t.TempDir(), time.Minute
				s.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "BATON_TELEGRAM_TOKEN=other", AgentToolsTokenEnv + "=stale"}
				if !granted {
					s.AgentTools = nil
				}
				run(bin, s)
				got, err := os.ReadFile(seen)
				if err != nil {
					t.Fatal(err)
				}
				want := ""
				if granted && name != "gemini" {
					want = AgentToolsTokenEnv + "=" + testToolsToken + "\n"
				}
				if string(got) != want {
					t.Fatalf("the agent's BATON_* variables = %q, want %q", got, want)
				}
			})
		}
	}
}
