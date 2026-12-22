package engines

import (
	"slices"
	"testing"
)

// TestClaudeArgs: the argv under an org policy that disables
// bypassPermissions: dontAsk plus an explicit allow-list, the variadic
// --allowedTools and --disallowedTools last (in that order, each ended by the
// next flag), the prompt not on argv (stdin).
func TestClaudeArgs(t *testing.T) {
	base := RunSpec{SessionID: "sid", CapUSD: 2.5, Prompt: "SECRET-PROMPT"}
	tests := []struct {
		name   string
		spec   func(RunSpec) RunSpec
		prefix []string
	}{
		{"plain", func(s RunSpec) RunSpec { return s },
			[]string{"-p", "--permission-mode", "dontAsk", "--session-id", "sid", "--max-budget-usd", "2.50", "--output-format", "stream-json", "--verbose"}},
		{"model", func(s RunSpec) RunSpec { s.Model = "claude-sonnet-5-5"; return s },
			[]string{"-p", "--permission-mode", "dontAsk", "--session-id", "sid", "--max-budget-usd", "2.50", "--output-format", "stream-json", "--verbose", "--model", "claude-sonnet-5-5"}},
		{"no tools, answer only", func(s RunSpec) RunSpec { s.NoTools = true; return s }, nil},
		{"user settings only", func(s RunSpec) RunSpec { s.UserSettingsOnly = true; return s },
			[]string{"-p", "--permission-mode", "dontAsk", "--session-id", "sid", "--max-budget-usd", "2.50", "--output-format", "stream-json", "--verbose",
				"--setting-sources", "user", "--strict-mcp-config"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ClaudeRunner{}.Args(tc.spec(base))
			if tc.prefix == nil {
				if i := slices.Index(got, "--output-format"); i < 0 || got[i+1] != "json" || slices.Contains(got, "--verbose") {
					t.Fatalf("a run without tools streams: %q", got)
				}
				return
			}
			tail := append(append([]string{"--allowedTools"}, ClaudeAllowed...), append([]string{"--disallowedTools"}, ClaudeDenied...)...)
			if want := append(slices.Clone(tc.prefix), tail...); !slices.Equal(got, want) {
				t.Fatalf("argv =\n%q\nwant\n%q", got, want)
			}
			if slices.Contains(got, "SECRET-PROMPT") || slices.Contains(got, "bypassPermissions") {
				t.Fatalf("argv carries the prompt or bypassPermissions: %q", got)
			}
		})
	}
}

func TestClaudeArgsProfile(t *testing.T) {
	var id string
	for _, p := range Profiles() {
		id = p.ID
		break
	}
	if id == "" {
		t.Skip("no profile")
	}
	got := ClaudeRunner{}.Args(RunSpec{SessionID: "sid", CapUSD: 1, Profile: id, Model: "m"})
	for _, kv := range [][2]string{{"--permission-mode", "dontAsk"}, {"--output-format", "stream-json"}, {"--setting-sources", "user"}, {"--model", "m"}} {
		if i := slices.Index(got, kv[0]); i < 0 || got[i+1] != kv[1] {
			t.Errorf("argv lacks %v: %q", kv, got)
		}
	}
	a, d := slices.Index(got, "--allowedTools"), slices.Index(got, "--disallowedTools")
	if a < 0 || d < a || !slices.Equal(got[a+1:d], ClaudeAllowed) || !slices.Equal(got[d+1:], ClaudeDenied) {
		t.Errorf("tool lists wrong: %q", got)
	}
	if !slices.Contains(got, "--verbose") || !slices.Contains(got, "--strict-mcp-config") {
		t.Errorf("profile flags missing: %q", got)
	}
}

// TestClaudeArgsNoTools: the autopilot's review agent starts with no tools at all, no repository
// settings and no MCP server, one turn, and nothing is allowed.
func TestClaudeArgsNoTools(t *testing.T) {
	got := ClaudeRunner{}.Args(RunSpec{SessionID: "sid", CapUSD: 1, Prompt: "P", NoTools: true})
	i := slices.Index(got, "--tools")
	if i < 0 || got[i+1] != "" {
		t.Fatalf("no --tools \"\" in %q", got)
	}
	for _, want := range []string{"--strict-mcp-config", "--max-turns", "1", "--disallowedTools", "Bash", "WebFetch", "Write"} {
		if !slices.Contains(got, want) {
			t.Errorf("argv lacks %q: %q", want, got)
		}
	}
	if slices.Contains(got, "--allowedTools") || slices.Contains(got, "bypassPermissions") || slices.Contains(got, "P") {
		t.Fatalf("argv allows tools or carries the prompt: %q", got)
	}
}

// TestClaudeArgsDenyWeb: an unattended run of a project that has not opted in gets neither
// WebFetch nor WebSearch (not allowed, and denied), and nothing else changes.
func TestClaudeArgsDenyWeb(t *testing.T) {
	got := ClaudeRunner{}.Args(RunSpec{SessionID: "sid", CapUSD: 1, DenyWeb: true})
	a, d := slices.Index(got, "--allowedTools"), slices.Index(got, "--disallowedTools")
	if a < 0 || d < a {
		t.Fatalf("tool lists missing: %q", got)
	}
	allowed, denied := got[a+1:d], got[d+1:]
	for _, w := range ClaudeWebTools {
		if slices.Contains(allowed, w) || !slices.Contains(denied, w) {
			t.Errorf("%s: allowed %v, denied %v", w, slices.Contains(allowed, w), slices.Contains(denied, w))
		}
	}
	for _, tool := range []string{"Bash", "Edit", "Read"} {
		if !slices.Contains(allowed, tool) {
			t.Errorf("%s no longer allowed: %q", tool, allowed)
		}
	}
	for _, want := range ClaudeDenied {
		if !slices.Contains(denied, want) {
			t.Errorf("denial %s lost", want)
		}
	}
	if len(allowed) != len(ClaudeAllowed)-len(ClaudeWebTools) {
		t.Errorf("allowed = %q", allowed)
	}
	// and the shared slice was not changed
	if !slices.Contains(ClaudeAllowed, "WebFetch") {
		t.Fatal("ClaudeAllowed was modified")
	}
	// without DenyWeb the web tools stay allowed (the project opted in, or no egress control)
	open := ClaudeRunner{}.Args(RunSpec{SessionID: "sid", CapUSD: 1})
	if !slices.Contains(open, "WebSearch") {
		t.Fatalf("default argv lost WebSearch: %q", open)
	}
}
