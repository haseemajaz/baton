// Package agents tracks live Claude Code and Codex sessions: hook events are
// appended to a spool by `baton hook` and ingested by `baton serve`; Codex
// state is tailed from its rollout logs. Brain MCP use is recorded as
// brain_events. Prompt text, tool output and file content are never stored.
package agents

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"baton/internal/events"
	"baton/internal/state"
)

const (
	maxActionLen   = 120
	spoolOffsetKey = "hook_spool_offset"
	spoolBatch     = 500
)

// spoolMax is the size above which a fully read spool is rotated (var for tests).
var spoolMax int64 = 10 << 20

// SpoolPath is the hook spool inside dataDir.
func SpoolPath(dataDir string) string { return filepath.Join(dataDir, "hooks", "spool.jsonl") }

// hookPayload is the part of the Claude Code hook stdin JSON that is read.
// Everything else (prompt, tool_response, message, ...) is dropped unread.
type hookPayload struct {
	SessionID        string                     `json:"session_id"`
	Cwd              string                     `json:"cwd"`
	ToolName         string                     `json:"tool_name"`
	NotificationType string                     `json:"notification_type"`
	HookEventName    string                     `json:"hook_event_name"`
	Model            json.RawMessage            `json:"model"`
	TranscriptPath   string                     `json:"transcript_path"`
	Message          string                     `json:"message"` // only to derive a missing notification_type
	ToolInput        map[string]json.RawMessage `json:"tool_input"`
}

// spoolPayload is what is written to the spool: sanitised, bounded fields.
type spoolPayload struct {
	SessionID        string `json:"session_id,omitempty"`
	Cwd              string `json:"cwd,omitempty"`
	ToolName         string `json:"tool_name,omitempty"`
	NotificationType string `json:"notification_type,omitempty"`
	HookEventName    string `json:"hook_event_name,omitempty"`
	Model            string `json:"model,omitempty"`
	TranscriptPath   string `json:"transcript_path,omitempty"`
	Action           string `json:"action,omitempty"`
	Target           string `json:"target,omitempty"`
}

type spoolLine struct {
	TS    int64        `json:"ts"`
	Event string       `json:"event"`
	P     spoolPayload `json:"p"`
}

// AppendHook sanitises a Claude Code hook payload and appends one JSON line
// {"ts":unix_ms,"event":event,"p":{...}} to <dataDir>/hooks/spool.jsonl with
// a single write. It never opens the database. An empty event falls back to
// the payload's hook_event_name.
func AppendHook(dataDir, event string, payload []byte) error {
	var h hookPayload
	if err := json.Unmarshal(payload, &h); err != nil {
		return fmt.Errorf("hook payload: %w", err)
	}
	if event == "" {
		event = h.HookEventName
	}
	nt := h.NotificationType
	if nt == "" && strings.Contains(strings.ToLower(h.Message), "permission") {
		nt = "permission_prompt"
	}
	action, target := deriveAction(h.ToolName, h.ToolInput)
	line, err := json.Marshal(spoolLine{
		TS:    time.Now().UnixMilli(),
		Event: cut(event, 64),
		P: spoolPayload{
			SessionID:        cut(h.SessionID, 128),
			Cwd:              cut(h.Cwd, 300),
			ToolName:         cut(h.ToolName, maxActionLen),
			NotificationType: cut(nt, 64),
			HookEventName:    cut(h.HookEventName, 64),
			Model:            cut(modelName(h.Model), maxActionLen),
			TranscriptPath:   cut(h.TranscriptPath, 300),
			Action:           action,
			Target:           target,
		},
	})
	if err != nil {
		return fmt.Errorf("encode spool line: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(SpoolPath(dataDir)), 0o700); err != nil {
		return fmt.Errorf("spool dir: %w", err)
	}
	f, err := os.OpenFile(SpoolPath(dataDir), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open spool: %w", err)
	}
	_, werr := f.Write(append(line, '\n'))
	cerr := f.Close()
	if werr != nil {
		return fmt.Errorf("write spool: %w", werr)
	}
	if cerr != nil {
		return fmt.Errorf("close spool: %w", cerr)
	}
	return nil
}

// modelName accepts "model" as a string or as an object with id/display_name.
func modelName(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
	}
	if json.Unmarshal(raw, &o) == nil {
		if o.ID != "" {
			return o.ID
		}
		return o.DisplayName
	}
	return ""
}

// deriveAction returns a short last action (tool plus a harmless argument:
// command name, file base name, brain note path or scope) and the brain
// target. Commands, contents and queries are never included.
func deriveAction(toolName string, in map[string]json.RawMessage) (action, target string) {
	if toolName == "" {
		return "", ""
	}
	str := func(k string) string {
		var s string
		if raw, ok := in[k]; ok {
			_ = json.Unmarshal(raw, &s)
		}
		return s
	}
	arg := ""
	switch toolName {
	case "Bash":
		arg = commandName(str("command"))
	case "Read", "Edit", "Write", "MultiEdit":
		arg = baseName(str("file_path"))
	case "NotebookEdit":
		arg = baseName(str("notebook_path"))
	case "Task", "Agent":
		arg = str("subagent_type")
	default:
		if strings.HasPrefix(toolName, "mcp__") {
			if k := brainTargetArg(toolName); k != "" {
				target = cut(str(k), maxActionLen)
				arg = target
			} else if _, isBrain := BrainOp(toolName); !isBrain {
				arg = str("path")
				if arg == "" {
					arg = str("scope")
				}
			}
		}
	}
	action = toolName
	if arg = strings.TrimSpace(arg); arg != "" {
		action += " " + arg
	}
	return cut(action, maxActionLen), target
}

// commandName is the program name of a shell command: the first word that is
// not an environment assignment (whose value may be a secret), as a base name.
func commandName(cmd string) string {
	for _, w := range strings.Fields(cmd) {
		w = strings.TrimLeft(w, "({$`\"'")
		if w == "" || w == "env" || w == "sudo" || isAssignment(w) {
			continue
		}
		w = strings.TrimRight(w, ";&|)}\"'`")
		return baseName(w)
	}
	return ""
}

func isAssignment(w string) bool {
	i := strings.IndexByte(w, '=')
	if i <= 0 {
		return false
	}
	for j, r := range w[:i] {
		if r != '_' && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (j == 0 || r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func baseName(p string) string {
	if p == "" {
		return ""
	}
	return filepath.Base(p)
}

// cut replaces control characters with spaces and truncates s to at most n
// bytes on a rune boundary.
func cut(s string, n int) string {
	if strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		s = strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return ' '
			}
			return r
		}, s)
	}
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// querier is satisfied by *state.DB and *sql.Tx.
type querier interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func getSetting(q querier, key string) string {
	var v string
	if err := q.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v); err != nil {
		return ""
	}
	return v
}

func setSetting(q querier, key, value string) error {
	_, err := q.Exec(`INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	if err != nil {
		return fmt.Errorf("set %s: %w", key, err)
	}
	return nil
}

// IngestSpool applies spool lines written since the stored offset (settings
// key hook_spool_offset) and returns how many events were applied. Lines are
// applied in order in batches; each batch commits together with the new
// offset, so a restart never applies a line twice. A trailing line without
// newline is left for the next call. After a full read, a spool over 10 MB
// is renamed to spool.1.jsonl (replacing the previous one) and the offset
// reset. resolve must not be called inside a transaction; it is called
// before each batch opens one.
func IngestSpool(db *state.DB, dataDir string, resolve func(cwd string) (projectID, itemID string)) (int, error) {
	path := SpoolPath(dataDir)
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("open spool: %w", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat spool: %w", err)
	}
	off, _ := strconv.ParseInt(getSetting(db, spoolOffsetKey), 10, 64)
	if off < 0 || off > fi.Size() {
		off = 0 // the spool was replaced
	}
	memo := memoResolve(resolve)
	n, off, err := ingestFrom(db, f, off, memo)
	if err != nil {
		return n, err
	}
	fi, err = f.Stat()
	if err != nil || off != fi.Size() || fi.Size() <= spoolMax {
		return n, nil
	}
	if err := os.Rename(path, filepath.Join(filepath.Dir(path), "spool.1.jsonl")); err != nil {
		return n, fmt.Errorf("rotate spool: %w", err)
	}
	// Drain lines a hook appended between the read and the rename.
	m, _, err := ingestFrom(db, f, off, memo)
	n += m
	if err != nil {
		return n, err
	}
	return n, setSetting(db, spoolOffsetKey, "0")
}

func memoResolve(resolve func(string) (string, string)) func(string) (string, string) {
	type pi struct{ p, i string }
	cache := map[string]pi{}
	return func(cwd string) (string, string) {
		if v, ok := cache[cwd]; ok {
			return v.p, v.i
		}
		p, i := "", ""
		if resolve != nil && cwd != "" {
			p, i = resolve(cwd)
		}
		cache[cwd] = pi{p, i}
		return p, i
	}
}

// ingestFrom reads complete lines from off and applies them in batches.
func ingestFrom(db *state.DB, f *os.File, off int64, resolve func(string) (string, string)) (int, int64, error) {
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return 0, off, fmt.Errorf("seek spool: %w", err)
	}
	br := bufio.NewReaderSize(f, 64<<10)
	total := 0
	for {
		var batch []HookEvent
		next := off
		eof := false
		for len(batch) < spoolBatch {
			line, err := br.ReadBytes('\n')
			if err != nil {
				if errors.Is(err, io.EOF) {
					eof = true
					break
				}
				return total, off, fmt.Errorf("read spool: %w", err)
			}
			next += int64(len(line))
			if e, ok := parseSpoolLine(line); ok {
				batch = append(batch, e)
			}
		}
		if next == off {
			return total, off, nil
		}
		if err := applyBatch(db, batch, resolve, func(q querier) error {
			return setSetting(q, spoolOffsetKey, strconv.FormatInt(next, 10))
		}); err != nil {
			return total, off, err
		}
		total += len(batch)
		off = next
		if eof {
			return total, off, nil
		}
	}
}

func parseSpoolLine(line []byte) (HookEvent, bool) {
	var l spoolLine
	if json.Unmarshal(line, &l) != nil || l.P.SessionID == "" {
		return HookEvent{}, false
	}
	ev := l.Event
	if ev == "" {
		ev = l.P.HookEventName
	}
	return HookEvent{
		TS: time.UnixMilli(l.TS), Event: ev, Tool: ToolClaude, Session: l.P.SessionID, Cwd: l.P.Cwd,
		ToolName: l.P.ToolName, NotificationType: l.P.NotificationType, Model: l.P.Model,
		TranscriptPath: l.P.TranscriptPath, Action: l.P.Action, Target: l.P.Target,
	}, true
}

// applyBatch resolves cwds, then applies evs and runs commit (for offsets)
// in one transaction; first-edit events are recorded after the commit.
func applyBatch(db *state.DB, evs []HookEvent, resolve func(string) (string, string), commit func(querier) error) error {
	type pi struct{ p, i string }
	res := make([]pi, len(evs))
	for i, e := range evs {
		res[i].p, res[i].i = resolve(e.Cwd)
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	edits := newEditTracker()
	for i, e := range evs {
		if err := applyEvent(tx, e, res[i].p, res[i].i, edits); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if commit != nil {
		if err := commit(tx); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	edits.record(db)
	return nil
}

// editTracker collects first-edit events of a batch, recorded after commit.
type editTracker struct {
	seen    map[string]bool
	pending []pendingEvent
}

type pendingEvent struct{ projectID, text string }

func newEditTracker() *editTracker { return &editTracker{seen: map[string]bool{}} }

func (t *editTracker) record(db *state.DB) {
	for _, p := range t.pending {
		_ = events.Record(db, "edit", p.projectID, p.text)
	}
}
