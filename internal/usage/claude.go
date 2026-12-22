// Package usage ingests Claude Code and Codex token usage logs into the
// state database and reports API-equivalent cost.
package usage

import (
	"bytes"
	"encoding/json"
	"time"
)

// Record is one model turn's token usage.
type Record struct {
	Tool, Session, MsgKey, CWD, Model string
	TS                                time.Time
	Input, Output                     int64
	CacheWrite5m, CacheWrite1h        int64
	CacheRead                         int64
}

// Tool names stored in the usage table.
const (
	ToolClaude = "claude"
	ToolCodex  = "codex"
)

var (
	markAssistant = []byte(`"assistant"`)
	markUsage     = []byte(`"usage"`)
)

type claudeLine struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionId"`
	CWD       string `json:"cwd"`
	Timestamp string `json:"timestamp"`
	UUID      string `json:"uuid"`
	Message   *struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage *struct {
			InputTokens              int64 `json:"input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
			CacheCreation            *struct {
				Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
				Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
			} `json:"cache_creation"`
		} `json:"usage"`
	} `json:"message"`
}

// ParseClaudeLine parses one Claude Code transcript line. It returns false for
// anything but an assistant message carrying usage (and for synthetic messages).
func ParseClaudeLine(line []byte) (Record, bool) {
	// Cheap prefilter: most lines are user/tool/progress lines.
	if !bytes.Contains(line, markAssistant) || !bytes.Contains(line, markUsage) {
		return Record{}, false
	}
	var l claudeLine
	if err := json.Unmarshal(line, &l); err != nil {
		return Record{}, false
	}
	if l.Type != "assistant" || l.Message == nil || l.Message.Usage == nil {
		return Record{}, false
	}
	m := l.Message
	if m.Model == "" || m.Model == "<synthetic>" {
		return Record{}, false
	}
	key := m.ID
	if key == "" {
		key = l.UUID
	}
	if key == "" {
		return Record{}, false
	}
	u := m.Usage
	r := Record{
		Tool:      ToolClaude,
		Session:   l.SessionID,
		MsgKey:    key,
		CWD:       l.CWD,
		Model:     m.Model,
		TS:        parseTS(l.Timestamp),
		Input:     u.InputTokens,
		Output:    u.OutputTokens,
		CacheRead: u.CacheReadInputTokens,
	}
	if cc := u.CacheCreation; cc != nil && cc.Ephemeral5m+cc.Ephemeral1h > 0 {
		r.CacheWrite5m, r.CacheWrite1h = cc.Ephemeral5m, cc.Ephemeral1h
	} else {
		// No TTL breakdown: the API's default cache TTL is 5 minutes.
		r.CacheWrite5m = u.CacheCreationInputTokens
	}
	return r, true
}

func parseTS(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}
