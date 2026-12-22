package dispatch

import (
	"baton/internal/engines"
)

// The agent adapters live in internal/engines; these names keep the
// dispatcher's API (and its callers) as they were.
type (
	// RunSpec is one agent run.
	RunSpec = engines.RunSpec
	// RunResult is what an agent run produced.
	RunResult = engines.Result
	// Runner runs one agent.
	Runner = engines.Runner
	// ClaudeRunner runs `claude -p`.
	ClaudeRunner = engines.ClaudeRunner
	// CodexRunner runs `codex exec`.
	CodexRunner = engines.CodexRunner
)

// ClaudeDenied are the tools a dispatched Claude run may not use.
var ClaudeDenied = engines.ClaudeDenied

// ClaudeAllowed are the tools a dispatched Claude run may use unasked.
var ClaudeAllowed = engines.ClaudeAllowed

// ServerRunner is the server role's Dispatcher.Runner: Claude runs get the
// token from token (read per run, so `baton connector set claude` applies
// without a restart); other engines run as DefaultRunner does.
func ServerRunner(token func() (string, error)) func(tool string) Runner {
	return func(tool string) Runner {
		if tool == ToolClaude {
			return ClaudeRunner{Bin: "claude", Token: token}
		}
		return DefaultRunner(tool)
	}
}

// DefaultRunner returns the real runner for tool (an engine id).
func DefaultRunner(tool string) Runner {
	return engines.For(tool, nil)
}
