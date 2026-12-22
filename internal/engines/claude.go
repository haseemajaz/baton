package engines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ClaudeDenied are the tools a dispatched Claude run may not use: pushing
// and reading secret files (best effort; a shell can still read them).
var ClaudeDenied = []string{"Bash(git push:*)", "Read(**/.env*)", "Read(**/*.pem)", "Read(**/*.key)", "Read(**/id_*)"}

// ClaudeAllowed are the tools a dispatched Claude run may use without asking.
// Under dontAsk anything not listed here (and not MCP) is denied, since there
// is nobody to approve it. ClaudeDenied still wins over this list.
//
// The read-only brain tools are allowed because the run prompt tells the agent
// to read the project's brain note (a run with --strict-mcp-config, like every
// server-role run, has no MCP server of that name, so naming them there is
// harmless). A server-role run's own tools come from its AgentTools grant.
var ClaudeAllowed = []string{"Bash", "Edit", "Write", "Read", "Glob", "Grep", "NotebookEdit", "TodoWrite", "WebFetch", "WebSearch", "Agent", "Skill",
	"mcp__brain__brain_read", "mcp__brain__brain_search", "mcp__brain__brain_context"}

// ClaudeRunner runs `claude -p` (flags verified against Claude Code 2.1.353:
// --permission-mode dontAsk with --allowedTools; bypassPermissions is
// silently ignored when an org policy sets disableBypassPermissionsMode, and
// the run would fall back to "default" and deny every Bash call).
// With RunSpec.Profile it runs against another provider's Anthropic-compatible
// endpoint with that provider's key, and never with the Claude token.
type ClaudeRunner struct {
	Bin string
	// Token returns the Claude OAuth token to hand to the agent as
	// CLAUDE_CODE_OAUTH_TOKEN (server role: credential claude-token); nil
	// leaves Claude's own login alone (Mac). Never used with a profile.
	Token func() (string, error)
}

// Args returns the claude argv after the binary. The prompt goes on stdin.
// --allowedTools and --disallowedTools are variadic, so they come last, in
// that order, each ended by the next flag (or the end of argv). A run streams its events (stream-json), so
// agent.log can be followed while it runs; only a run without tools prints its answer alone. A profile
// run also needs the stream's usage for the cost watchdog (Claude Code prices other providers' models
// by Anthropic's table or not at all), loads only user settings and gets the
// profile's non-secret variables through --settings, which outranks user
// settings (and settings env outranks the process env): a repository's
// .claude settings cannot redirect the key, and neither can the Mac's own
// ~/.claude/settings.json. The key itself stays in the process env.
func (ClaudeRunner) Args(s RunSpec) []string {
	format := "stream-json"
	if s.NoTools && s.Profile == "" {
		format = "json"
	}
	args := []string{"-p", "--permission-mode", "dontAsk",
		"--session-id", s.SessionID,
		"--max-budget-usd", strconv.FormatFloat(s.CapUSD, 'f', 2, 64),
		"--output-format", format}
	if format == "stream-json" { // -p refuses stream-json without it
		args = append(args, "--verbose")
	}
	if s.NoTools {
		// No tool of any kind, no repository settings and no MCP server, one turn: the answer is text.
		args = append(args, "--tools", "", "--max-turns", "1", "--setting-sources", "user", "--strict-mcp-config")
	} else if s.Profile != "" || s.UserSettingsOnly {
		// --strict-mcp-config: only MCP servers from --mcp-config (Baton's agent tools at most), so
		// a repository's .mcp.json cannot start servers that inherit the key.
		args = append(args, "--setting-sources", "user", "--strict-mcp-config")
	} else if s.hasAgentTools() {
		args = append(args, "--strict-mcp-config")
	}
	if s.hasAgentTools() {
		args = append(args, "--mcp-config", claudeMCPConfig(s.AgentTools))
	}
	if s.Profile != "" {
		args = append(args, "--settings", profileSettings(s))
	}
	if s.Model != "" {
		args = append(args, "--model", s.Model)
	}
	if s.NoTools {
		// nothing to allow; the denials stay as a second line (variadic flag last)
		return append(append(args, "--disallowedTools"), "Bash", "Edit", "Write", "NotebookEdit", "WebFetch", "WebSearch", "Agent", "Skill")
	}
	allowed := slices.Clone(ClaudeAllowed)
	if s.hasAgentTools() {
		allowed = append(allowed, claudeToolNames(s.AgentTools)...)
	}
	if s.DenyWeb {
		allowed = slices.DeleteFunc(allowed, func(t string) bool { return slices.Contains(ClaudeWebTools, t) })
		args = append(append(args, "--allowedTools"), allowed...)
		return append(append(append(args, "--disallowedTools"), ClaudeDenied...), ClaudeWebTools...)
	}
	args = append(append(args, "--allowedTools"), allowed...)
	return append(append(args, "--disallowedTools"), ClaudeDenied...)
}

// ClaudeWebTools are the tools that fetch pages: withheld from unattended runs of a project that has
// not opted in (RunSpec.DenyWeb).
var ClaudeWebTools = []string{"WebFetch", "WebSearch"}

// profileSettings is the --settings JSON of a profile run: the profile's
// variables without credentials (an empty one, like OpenRouter's
// ANTHROPIC_API_KEY, is kept: it cancels a setting), the endpoint pinned.
func profileSettings(s RunSpec) string {
	env := map[string]string{}
	for _, kv := range s.EngineEnv {
		k, v, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "ANTHROPIC_") || strings.HasPrefix(k, "CLAUDE_CODE_") {
			if v == "" || !slices.Contains(credVars, k) {
				env[k] = v
			}
		}
	}
	if p, ok := GetProfile(s.Profile); ok {
		env["ANTHROPIC_BASE_URL"] = p.BaseURL
	}
	b, _ := json.Marshal(map[string]any{"env": env})
	return string(b)
}

// claudeResult is the result object `claude -p` prints last (json) or as
// the "result" event (stream-json).
type claudeResult struct {
	Type    string       `json:"type"`
	Result  string       `json:"result"`
	IsError bool         `json:"is_error"`
	Subtype string       `json:"subtype"`
	USD     float64      `json:"total_cost_usd"`
	Usage   *claudeUsage `json:"usage"`
	// PermissionDenials are the tool calls refused in a run without a human
	// to approve them (org policy, dontAsk and an allow-list).
	PermissionDenials []claudeDenial `json:"permission_denials"`
	Message           *struct {
		ID    string       `json:"id"`
		Usage *claudeUsage `json:"usage"`
	} `json:"message"`
}

type claudeDenial struct {
	Tool  string         `json:"tool_name"`
	Input map[string]any `json:"tool_input"`
}

// denialLine renders a denial as one line: the tool and its main input.
// It is not cut: secrets are scrubbed first (a token cut at the boundary
// would escape the scrub), then ClipDenial shortens it.
func denialLine(d claudeDenial) string {
	detail := ""
	for _, k := range []string{"command", "file_path", "path", "url", "pattern", "query", "description"} {
		if v, ok := d.Input[k].(string); ok && v != "" {
			detail = v
			break
		}
	}
	if detail == "" && len(d.Input) > 0 {
		b, _ := json.Marshal(d.Input)
		detail = string(b)
	}
	return strings.TrimSuffix(strings.Join(strings.Fields(d.Tool+": "+detail), " "), ":")
}

// ClipDenial shortens a denial line to DenialWidth bytes (on a rune
// boundary). Call it after scrubbing credentials, never before.
func ClipDenial(line string) string {
	if len(line) <= DenialWidth {
		return line
	}
	cut := DenialWidth - 3
	for cut > 0 && !utf8.RuneStart(line[cut]) {
		cut--
	}
	return line[:cut] + "..."
}

// IsMCPDenial reports whether a denial line is of an MCP tool.
func IsMCPDenial(line string) bool { return strings.HasPrefix(line, "mcp__") }

type claudeUsage struct {
	Input      int64 `json:"input_tokens"`
	Output     int64 `json:"output_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
}

// claudeParser reads claude's output one line at a time: the result object
// (json, or stream-json's result event) and, in stream-json, each
// assistant message's usage (latest per message id, summed).
type claudeParser struct {
	model string
	res   claudeResult
	seen  bool
	msgs  map[string]claudeUsage
	cum   *Usage
}

func (p *claudeParser) usage() *Usage { return p.cum }

func (p *claudeParser) line(b []byte) {
	line := jsonLine(b)
	if line == nil {
		return
	}
	var ev claudeResult
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	switch {
	case ev.Type == "assistant" && ev.Message != nil && ev.Message.Usage != nil:
		if p.msgs == nil {
			p.msgs = map[string]claudeUsage{}
		}
		p.msgs[ev.Message.ID] = *ev.Message.Usage
		u := &Usage{Model: p.model}
		for _, m := range p.msgs {
			u.Input += max(m.Input, 0)
			u.Output += max(m.Output, 0)
			u.CacheWrite += max(m.CacheWrite, 0)
			u.CacheRead += max(m.CacheRead, 0)
		}
		p.cum = u
	case ev.Type == "result" || (ev.Type == "" && (ev.Result != "" || ev.Subtype != "" || ev.Usage != nil)):
		p.res, p.seen = ev, true
		if ev.Usage != nil {
			p.cum = &Usage{Model: p.model, Input: max(ev.Usage.Input, 0), Output: max(ev.Usage.Output, 0),
				CacheRead: max(ev.Usage.CacheRead, 0), CacheWrite: max(ev.Usage.CacheWrite, 0)}
		}
	}
}

// Run implements Runner. USD comes from the result's total_cost_usd.
func (c ClaudeRunner) Run(ctx context.Context, s RunSpec) Result {
	switch {
	case s.Profile != "":
		if !hasValue(s.EngineEnv, "ANTHROPIC_AUTH_TOKEN") {
			return Result{Err: fmt.Errorf("claude profile %s: no key (set it with `baton connector set %s`)", s.Profile, profileConnector(s.Profile))}
		}
		s.Env = withPins(isolate(s.Env, Claude, s.Profile, s.EngineEnv), pins(Claude, s.Profile, s.Model, s.EngineEnv))
	case c.Token != nil:
		tok, err := c.Token()
		if err == nil && tok == "" {
			err = errors.New("empty")
		}
		if err != nil {
			return Result{Err: fmt.Errorf("claude token (credential claude-token; set it with `baton connector set claude`): %w", err)}
		}
		// The token goes only to Anthropic: no inherited endpoint or key.
		env := WithoutEnv(isolate(s.Env, Claude, "", nil), ClaudeTokenEnv, "ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY")
		s.Env = append(env, ClaudeTokenEnv+"="+tok)
	default:
		s.Env = isolate(s.Env, Claude, "", nil)
	}
	s.Env = withAgentTools(s.Env, s)
	p := &claudeParser{model: s.Model}
	_, readErr, err := streamRun(ctx, s, binOr(c.Bin, "claude"), c.Args(s), procOpts{}, p.line, p.usage)
	res := p.res
	if s.Profile == "" && !p.seen {
		p.cum = nil // Claude's own runs report usage with their result only; without one Baton prices the session
	}
	out := Result{USD: max(res.USD, 0), Summary: strings.TrimSpace(res.Result), Usage: p.cum}
	switch {
	case err != nil:
		out.Err = err
	case !p.seen && readErr != nil:
		out.Err = fmt.Errorf("claude output: no result (%w)", readErr)
	case !p.seen:
		out.Err = errors.New("claude output: no result")
	case res.IsError:
		out.Err = fmt.Errorf("claude: %s", res.Subtype)
	}
	if out.Err != nil && res.Subtype != "" && !strings.Contains(out.Err.Error(), res.Subtype) {
		out.Err = fmt.Errorf("%w (%s)", out.Err, res.Subtype)
	}
	var mcp []string
	for _, d := range res.PermissionDenials {
		line := denialLine(d)
		switch {
		case IsMCPDenial(line):
			// Not what stopped the run (an MCP server the run was never to
			// use): logged, not reported as the Blocked reason.
			mcp = append(mcp, ClipDenial(scrubText(line, ProfileSecrets(s.Env))))
		case len(out.Denials) < MaxDenials:
			out.Denials = append(out.Denials, line)
		}
	}
	if len(mcp) > 0 {
		slog.Warn("claude: MCP tool calls denied", "run", s.RunID, "denied", mcp)
	}
	finishText(s, &out)
	return out
}

func hasValue(env []string, name string) bool {
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); k == name && v != "" {
			return true
		}
	}
	return false
}

func profileConnector(id string) string {
	if p, ok := GetProfile(id); ok {
		return p.Connector
	}
	return id
}

// CodexRunner runs `codex exec` (flags verified against the installed codex
// exec --help). Codex reports no price: USD is 0.
type CodexRunner struct{ Bin string }

// Args returns the codex argv after the binary; "-" reads the prompt from stdin.
func (CodexRunner) Args(s RunSpec) []string {
	args := []string{"exec", "-C", s.Worktree, "-s", "danger-full-access"}
	if s.Model != "" {
		args = append(args, "-m", s.Model)
	}
	if s.hasAgentTools() {
		args = append(args, codexToolArgs(s.AgentTools)...)
	}
	return append(args, "--json", "-o", s.summaryFile(), "-")
}

// Run implements Runner. The summary is the last agent message (-o file).
func (c CodexRunner) Run(ctx context.Context, s RunSpec) Result {
	s.Env = withAgentTools(isolate(s.Env, Codex, "", nil), s)
	err := runAgent(ctx, s, binOr(c.Bin, "codex"), c.Args(s), nil)
	b, _ := os.ReadFile(s.summaryFile())
	return Result{Summary: strings.TrimSpace(string(b)), Err: err}
}
