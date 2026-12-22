package engines

import (
	"encoding/json"
	"slices"
	"strings"
)

// AgentToolsServer is the name of Baton's per-run MCP server in an agent's configuration. It is not
// "baton" or "brain", so it never merges with a server of the same name in a user's own config.
const AgentToolsServer = "batonrun"

// AgentToolsTokenEnv carries the run's bearer token to the agent's MCP client: the token is never on
// argv or in a file (Claude expands ${...} in --mcp-config headers; Codex reads bearer_token_env_var).
const AgentToolsTokenEnv = "BATON_MCP_TOKEN"

// AgentTools is a run's grant of Baton's agent tools (internal/agenttools): the loopback URL of the
// MCP endpoint, the run's bearer token and the tool names it may call.
type AgentTools struct {
	URL, Token string
	Names      []string
}

// claudeMCPConfig is the inline --mcp-config of a run with agent tools: Baton's server only, the token
// as a variable reference.
func claudeMCPConfig(t *AgentTools) string {
	cfg := map[string]any{"mcpServers": map[string]any{AgentToolsServer: map[string]any{
		"type": "http", "url": t.URL,
		"headers": map[string]string{"Authorization": "Bearer ${" + AgentToolsTokenEnv + "}"},
	}}}
	b, _ := json.Marshal(cfg)
	return string(b)
}

// claudeToolNames are the --allowedTools entries of the granted tools.
func claudeToolNames(t *AgentTools) []string {
	out := make([]string, 0, len(t.Names))
	for _, n := range t.Names {
		out = append(out, "mcp__"+AgentToolsServer+"__"+n)
	}
	return out
}

// codexToolArgs are the -c overrides that give a Codex run Baton's server and only the granted tools.
func codexToolArgs(t *AgentTools) []string {
	names, _ := json.Marshal(t.Names)
	url, _ := json.Marshal(t.URL)
	prefix := "mcp_servers." + AgentToolsServer + "."
	return []string{
		"-c", prefix + "url=" + string(url),
		"-c", prefix + `bearer_token_env_var="` + AgentToolsTokenEnv + `"`,
		"-c", prefix + "enabled_tools=" + string(names),
	}
}

// withAgentTools puts the run's token into env as AgentToolsTokenEnv, or removes an inherited one when
// the run has no grant (or no tools at all).
func withAgentTools(env []string, s RunSpec) []string {
	env = WithoutEnv(env, AgentToolsTokenEnv)
	if s.AgentTools == nil || s.NoTools || strings.TrimSpace(s.AgentTools.Token) == "" {
		return env
	}
	return append(env, AgentToolsTokenEnv+"="+s.AgentTools.Token)
}

// keepAgentTools gives the agent process the token withAgentTools put into s.Env, after AgentEnv dropped
// it with every other BATON_* secret. Only the token of this run's own grant passes: a value that came
// from anywhere else, or an engine that was not given the tools, gets none.
func keepAgentTools(env []string, s RunSpec) []string {
	if !s.hasAgentTools() || !slices.Contains(s.Env, AgentToolsTokenEnv+"="+s.AgentTools.Token) {
		return WithoutEnv(env, AgentToolsTokenEnv)
	}
	return withAgentTools(env, s)
}

// hasAgentTools reports whether the run starts with Baton's MCP server.
func (s RunSpec) hasAgentTools() bool { return s.AgentTools != nil && !s.NoTools }
