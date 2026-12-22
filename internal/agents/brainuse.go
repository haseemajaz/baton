package agents

import (
	"fmt"
	"strings"
	"time"

	"baton/internal/state"
)

// brainOps maps the brain MCP tool names (without the mcp__brain__ prefix)
// to the op stored in brain_events.
var brainOps = map[string]string{
	"brain_context":       "context",
	"brain_search":        "search",
	"brain_read":          "read",
	"brain_remember":      "write",
	"brain_log":           "log",
	"brain_mark_reviewed": "review",
}

const brainToolPrefix = "mcp__brain__"

// BrainOp returns the brain_events op for a tool name such as
// mcp__brain__brain_read, and false for every other tool.
func BrainOp(toolName string) (string, bool) {
	name, ok := strings.CutPrefix(toolName, brainToolPrefix)
	if !ok {
		return "", false
	}
	op, ok := brainOps[name]
	return op, ok
}

// brainTargetArg is the tool argument whose value becomes the event target:
// a vault-relative note path, or the search scope. Never the query or content.
func brainTargetArg(toolName string) string {
	switch toolName {
	case brainToolPrefix + "brain_search":
		return "scope"
	case brainToolPrefix + "brain_read", brainToolPrefix + "brain_remember", brainToolPrefix + "brain_mark_reviewed":
		return "path"
	}
	return ""
}

// BrainEvent is one row of brain_events.
type BrainEvent struct {
	TS        time.Time
	Tool      string // claude | codex | baton
	Session   string
	ProjectID string
	Op        string // context | search | read | write | log | review
	Target    string // note path or search scope; never content
	Origin    string // session | baton
}

// RecordBrainEvent stores e. An empty Origin is "session"; a zero TS is now.
func RecordBrainEvent(db *state.DB, e BrainEvent) error {
	return insertBrainEvent(db, e)
}

func insertBrainEvent(q querier, e BrainEvent) error {
	if e.Origin == "" {
		e.Origin = "session"
	}
	if e.TS.IsZero() {
		e.TS = time.Now()
	}
	_, err := q.Exec(`INSERT INTO brain_events (ts, tool, session, project_id, op, target, origin) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.TS.UnixMilli(), e.Tool, e.Session, e.ProjectID, e.Op, cut(e.Target, maxActionLen), e.Origin)
	if err != nil {
		return fmt.Errorf("record brain event: %w", err)
	}
	return nil
}
