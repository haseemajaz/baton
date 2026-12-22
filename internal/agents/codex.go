package agents

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"

	"baton/internal/state"
)

// Codex rollout lines used here, confirmed read-only against real files in
// ~/.codex/sessions (2026-06 .. 2026-12, plain and .jsonl.zst):
//
//	{"timestamp", "type":"session_meta", "payload":{"id","cwd",...}}
//	{"type":"turn_context", "payload":{"model","cwd",...}}
//	{"type":"event_msg", "payload":{"type":"task_started"|"task_complete"|"turn_aborted"}}
//	{"type":"event_msg", "payload":{"type":"item_completed", "item":{"type":"CommandExecution","command":[...]}}}
//	{"type":"event_msg", "payload":{"type":"item_completed", "item":{"type":"McpToolCall","server","tool","arguments"}}}
//	{"type":"event_msg", "payload":{"type":"mcp_tool_call_end", "invocation":{"server","tool","arguments"}}}
//	{"type":"response_item", "payload":{"type":"custom_tool_call"|"function_call","name","input"|"arguments"}}
//
// Older rollouts use function_call name "shell" (arguments {"command":[argv]})
// or "exec_command" (arguments {"cmd":"..."}). Code-mode Codex wraps tool use in custom_tool_call name "exec" whose input
// is JavaScript calling tools.<name>(...). exec_command_begin,
// patch_apply_begin and *_approval_request come from older Codex versions and
// were not found in current files; they are handled the same way. A file
// carries either item_completed McpToolCall or mcp_tool_call_end, never both.

const (
	codexWindow   = 2 * time.Hour
	codexTailKey  = "codex_tail:"
	codexTailKeep = 7 * 24 * time.Hour
	// codexRunDoneKey marks a run whose codex dir is fully ingested (settings
	// key codex_run_done:<run id>).
	codexRunDoneKey = "codex_run_done:"
	// codexRunSlack widens a run's window on both sides for clock jitter
	// between the runner's start and the rollout's session_meta.
	codexRunSlack = 2 * time.Minute
)

// codexTail is the per-rollout ingest state kept in settings
// (codex_tail:<path without .zst>). Off counts decompressed bytes, so the
// plain file and its later .zst compression share one tail.
type codexTail struct {
	Off     int64  `json:"off"`
	Size    int64  `json:"size"`
	Mtime   int64  `json:"mtime"`
	Session string `json:"session,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	Model   string `json:"model,omitempty"`
	Seen    int64  `json:"seen"`
	// Skip marks a rollout that does not belong to the run whose dir holds it
	// (see IngestCodexRuns); it is never read again.
	Skip bool `json:"skip,omitempty"`
}

// IngestCodex tails Codex rollout files under codexDir modified within the
// last 2 h (never following symlinks; plain and .zst) and applies their
// session events and brain MCP calls. Per-file offsets live in settings.
func IngestCodex(db *state.DB, codexDir string, resolve func(cwd string) (projectID, itemID string), now time.Time) error {
	if _, err := os.Lstat(codexDir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	errs := ingestCodexTree(db, codexDir, memoResolve(resolve), nil, now)
	pruneCodexTails(db, now)
	return errors.Join(errs...)
}

// IngestCodexRuns is IngestCodex for the server role's run logs
// (<agent home>/logs/<run>/codex, moved there by the runner). The agent user
// writes them, so only the dirs of Codex runs Baton knows are read, and only
// the rollouts that run started:
//
//   - the rollout's session_meta timestamp lies within the run's window,
//     [started, ended (or now)] widened by codexRunSlack, and
//   - its cwd is the run's worktree or below it (when the run has one).
//
// Any other rollout in the dir is ignored. A run that is no longer running
// is done once a pass that began after it ended has read its dir without
// error; done runs are not walked again.
func IngestCodexRuns(db *state.DB, logsDir string, resolve func(cwd string) (projectID, itemID string), now time.Time) error {
	ents, err := os.ReadDir(logsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	type runInfo struct {
		state, worktree string
		started, ended  int64
	}
	known := map[string]runInfo{}
	rows, err := db.Query(`SELECT id, state, started, ended, worktree FROM runs WHERE tool = 'codex'`)
	if err != nil {
		return fmt.Errorf("runs: %w", err)
	}
	for rows.Next() {
		var id string
		var ri runInfo
		if rows.Scan(&id, &ri.state, &ri.started, &ri.ended, &ri.worktree) == nil {
			known[id] = ri
		}
	}
	_ = rows.Close()
	done := map[string]bool{}
	rows, err = db.Query(`SELECT key FROM settings WHERE key LIKE ?`, codexRunDoneKey+"%")
	if err != nil {
		return fmt.Errorf("done runs: %w", err)
	}
	for rows.Next() {
		var k string
		if rows.Scan(&k) == nil {
			id := strings.TrimPrefix(k, codexRunDoneKey)
			if _, ok := known[id]; !ok { // run row gone: forget the mark
				_, _ = db.Exec(`DELETE FROM settings WHERE key = ?`, k)
				continue
			}
			done[id] = true
		}
	}
	_ = rows.Close()
	memo := memoResolve(resolve)
	var errs []error
	for _, e := range ents {
		ri, ok := known[e.Name()]
		if !e.IsDir() || !ok || done[e.Name()] { // a link is not a dir here
			continue
		}
		dir := filepath.Join(logsDir, e.Name(), "codex")
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			continue
		}
		from := time.Unix(ri.started, 0).Add(-codexRunSlack)
		to := now
		finished := ri.state != "running" && ri.state != "queued" && ri.ended > 0 && !now.Before(time.Unix(ri.ended, 0))
		if finished {
			to = time.Unix(ri.ended, 0)
		}
		to = to.Add(codexRunSlack)
		worktree := ri.worktree
		accept := func(start time.Time, cwd string) bool {
			if start.Before(from) || start.After(to) {
				return false
			}
			return worktree == "" || cwd == worktree || strings.HasPrefix(cwd, strings.TrimSuffix(worktree, "/")+"/")
		}
		runErrs := ingestCodexTree(db, dir, memo, accept, now)
		errs = append(errs, runErrs...)
		if finished && len(runErrs) == 0 {
			_ = setSetting(db, codexRunDoneKey+e.Name(), "1")
		}
	}
	pruneCodexTails(db, now)
	return errors.Join(errs...)
}

// ingestCodexTree ingests the recent rollouts below codexDir. A non-nil
// accept is asked, with the session's start time and cwd from its
// session_meta, whether a rollout may be attributed; a refused rollout is
// remembered as skipped.
func ingestCodexTree(db *state.DB, codexDir string, memo func(string) (string, string), accept func(start time.Time, cwd string) bool, now time.Time) []error {
	var errs []error
	walkErr := filepath.WalkDir(codexDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			errs = append(errs, err)
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		name := d.Name()
		rollout := strings.HasPrefix(name, "rollout-") && (strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.zst"))
		if !rollout {
			return nil
		}
		fi, err := d.Info()
		if err != nil || now.Sub(fi.ModTime()) > codexWindow {
			return nil
		}
		if err := ingestCodexFile(db, path, fi, memo, accept, now); err != nil {
			errs = append(errs, err)
		}
		return nil
	})
	if walkErr != nil {
		errs = append(errs, walkErr)
	}
	return errs
}

func ingestCodexFile(db *state.DB, path string, fi fs.FileInfo, resolve func(string) (string, string), accept func(time.Time, string) bool, now time.Time) error {
	zst := strings.HasSuffix(path, ".zst")
	key := codexTailKey + strings.TrimSuffix(path, ".zst")
	var tail codexTail
	if v := getSetting(db, key); v != "" {
		_ = json.Unmarshal([]byte(v), &tail)
	}
	if tail.Size == fi.Size() && tail.Mtime == fi.ModTime().UnixNano() {
		return nil
	}
	if !zst && tail.Off > fi.Size() {
		tail = codexTail{} // replaced by a shorter file
	}
	if tail.Session == "" {
		tail.Session = codexFileSession(filepath.Base(path))
	}
	if tail.Skip { // refused earlier: only note that it changed
		tail.Size, tail.Mtime, tail.Seen = fi.Size(), fi.ModTime().UnixNano(), now.Unix()
		return storeCodexTail(db, key, tail)
	}
	// No link is followed and a FIFO does not block (another user may write
	// the dir); only a regular file is read.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	if ofi, err := f.Stat(); err != nil || !ofi.Mode().IsRegular() {
		return fmt.Errorf("open %s: not a regular file", path)
	}
	var r io.Reader = f
	if zst {
		dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return fmt.Errorf("zstd %s: %w", path, err)
		}
		defer dec.Close()
		r = dec
	}
	switch {
	case tail.Off > 0 && !zst:
		if _, err := f.Seek(tail.Off, io.SeekStart); err != nil {
			return fmt.Errorf("seek %s: %w", path, err)
		}
	case tail.Off > 0: // a zstd stream cannot seek: decode and drop the ingested part
		if n, err := io.CopyN(io.Discard, r, tail.Off); err != nil || n != tail.Off {
			return fmt.Errorf("skip %s: %w", path, err)
		}
	}
	br := bufio.NewReaderSize(r, 1<<20)
	var evs []HookEvent
	fallback := fi.ModTime()
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 && (err == nil || zst) {
			first := tail.Off == 0
			tail.Off += int64(len(line))
			if first && accept != nil && !codexAccepts(line, accept) {
				tail.Skip, evs = true, nil
				break
			}
			evs = append(evs, codexLineEvents(line, &tail, fallback)...)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
	}
	tail.Size, tail.Mtime, tail.Seen = fi.Size(), fi.ModTime().UnixNano(), now.Unix()
	b, err := json.Marshal(tail)
	if err != nil {
		return fmt.Errorf("encode tail: %w", err)
	}
	return applyBatch(db, evs, resolve, func(q querier) error { return setSetting(q, key, string(b)) })
}

func storeCodexTail(db *state.DB, key string, tail codexTail) error {
	b, err := json.Marshal(tail)
	if err != nil {
		return fmt.Errorf("encode tail: %w", err)
	}
	return setSetting(db, key, string(b))
}

// codexAccepts applies accept to a rollout's first line, which must be its
// session_meta; a file that does not start so cannot be tied to a run.
func codexAccepts(line []byte, accept func(time.Time, string) bool) bool {
	var l codexLine
	if json.Unmarshal(line, &l) != nil || l.Type != "session_meta" {
		return false
	}
	var p codexPayload
	if json.Unmarshal(l.Payload, &p) != nil {
		return false
	}
	for _, ts := range []string{p.Timestamp, l.Timestamp} {
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			return accept(t, p.Cwd)
		}
	}
	return false
}

// codexFileSession derives the session id from rollout-<YYYY-MM-DDThh-mm-ss>-<id>.jsonl[.zst].
func codexFileSession(name string) string {
	s := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(name, "rollout-"), ".zst"), ".jsonl")
	if len(s) > 20 && s[19] == '-' {
		return s[20:]
	}
	return s
}

func pruneCodexTails(db *state.DB, now time.Time) {
	rows, err := db.Query(`SELECT key, value FROM settings WHERE key LIKE 'codex_tail:%'`)
	if err != nil {
		return
	}
	var stale []string
	for rows.Next() {
		var k, v string
		if rows.Scan(&k, &v) != nil {
			continue
		}
		var t codexTail
		if json.Unmarshal([]byte(v), &t) == nil && t.Seen > 0 && now.Sub(time.Unix(t.Seen, 0)) > codexTailKeep {
			stale = append(stale, k)
		}
	}
	_ = rows.Close()
	for _, k := range stale {
		_, _ = db.Exec(`DELETE FROM settings WHERE key = ?`, k)
	}
}

type codexLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexInvocation struct {
	Server    string                     `json:"server"`
	Tool      string                     `json:"tool"`
	Arguments map[string]json.RawMessage `json:"arguments"`
}

type codexPayload struct {
	Type       string           `json:"type"`
	ID         string           `json:"id"`
	Timestamp  string           `json:"timestamp"`
	Cwd        string           `json:"cwd"`
	Model      string           `json:"model"`
	Name       string           `json:"name"`
	Input      string           `json:"input"`
	Arguments  string           `json:"arguments"`
	Command    json.RawMessage  `json:"command"`
	Invocation *codexInvocation `json:"invocation"`
	Item       *struct {
		Type      string                     `json:"type"`
		Command   json.RawMessage            `json:"command"`
		Server    string                     `json:"server"`
		Tool      string                     `json:"tool"`
		Arguments map[string]json.RawMessage `json:"arguments"`
	} `json:"item"`
}

var (
	codexMarks  = [][]byte{[]byte(`"session_meta"`), []byte(`"turn_context"`), []byte(`"event_msg"`), []byte(`"response_item"`)}
	jsToolRe    = regexp.MustCompile(`tools\.([A-Za-z0-9_]+)\s*\(`)
	jsCmdRe     = regexp.MustCompile(`\bcmd\s*:\s*["'` + "`" + `]([^"'` + "`" + `]*)`)
	jsPatchMark = "tools.apply_patch("
)

// codexLineEvents turns one rollout line into session events, updating the
// tail's session, cwd and model from session_meta and turn_context.
func codexLineEvents(line []byte, tail *codexTail, fallback time.Time) []HookEvent {
	marked := false
	for _, m := range codexMarks {
		if bytes.Contains(line, m) {
			marked = true
			break
		}
	}
	if !marked {
		return nil
	}
	var l codexLine
	if json.Unmarshal(line, &l) != nil {
		return nil
	}
	var p codexPayload
	if json.Unmarshal(l.Payload, &p) != nil {
		return nil
	}
	ts := fallback
	if t, err := time.Parse(time.RFC3339Nano, l.Timestamp); err == nil {
		ts = t
	}
	mk := func(event string) HookEvent {
		return HookEvent{TS: ts, Event: event, Tool: ToolCodex, Session: tail.Session, Cwd: tail.Cwd, Model: tail.Model}
	}
	tool := func(name string, args map[string]json.RawMessage) []HookEvent {
		e := mk("PreToolUse")
		e.ToolName = name
		e.Action, e.Target = deriveAction(name, args)
		return []HookEvent{e}
	}
	exec := func(cmd json.RawMessage) []HookEvent {
		e := mk("PreToolUse")
		e.ToolName = "exec"
		e.Action = cut(strings.TrimSpace("exec "+commandName(codexCommand(cmd))), maxActionLen)
		return []HookEvent{e}
	}
	switch l.Type {
	case "session_meta":
		if p.ID != "" {
			tail.Session = p.ID
		}
		if p.Cwd != "" {
			tail.Cwd = p.Cwd
		}
		return []HookEvent{mk("SessionStart")}
	case "turn_context":
		if p.Model != "" {
			tail.Model = p.Model
		}
		if p.Cwd != "" {
			tail.Cwd = p.Cwd
		}
		return nil
	case "event_msg":
		switch {
		case p.Type == "task_started":
			return []HookEvent{mk("UserPromptSubmit")}
		case p.Type == "task_complete" || p.Type == "turn_aborted":
			return []HookEvent{mk("Stop")}
		case strings.HasSuffix(p.Type, "_approval_request"):
			e := mk("PermissionRequest")
			if len(p.Command) > 0 {
				e.Action = cut("exec "+commandName(codexCommand(p.Command)), maxActionLen)
			}
			return []HookEvent{e}
		case p.Type == "exec_command_begin":
			return exec(p.Command)
		case p.Type == "patch_apply_begin":
			return tool("apply_patch", nil)
		case p.Type == "mcp_tool_call_end" && p.Invocation != nil:
			return tool("mcp__"+p.Invocation.Server+"__"+p.Invocation.Tool, p.Invocation.Arguments)
		case p.Type == "item_completed" && p.Item != nil:
			switch p.Item.Type {
			case "CommandExecution":
				return exec(p.Item.Command)
			case "McpToolCall":
				return tool("mcp__"+p.Item.Server+"__"+p.Item.Tool, p.Item.Arguments)
			case "FileChange":
				return tool("apply_patch", nil)
			}
		}
	case "response_item":
		if p.Type != "custom_tool_call" && p.Type != "function_call" {
			return nil
		}
		if p.Name == "apply_patch" || strings.Contains(p.Input, jsPatchMark) {
			return tool("apply_patch", nil)
		}
		switch p.Name {
		case "shell", "shell_command", "container.exec", "exec_command":
			var a struct {
				Command json.RawMessage `json:"command"`
				Cmd     json.RawMessage `json:"cmd"`
			}
			if json.Unmarshal([]byte(p.Arguments), &a) == nil {
				if len(a.Command) == 0 {
					a.Command = a.Cmd
				}
				if len(a.Command) > 0 {
					return exec(a.Command)
				}
			}
		}
		e := mk("PreToolUse")
		e.ToolName = p.Name
		e.Action = cut(p.Name, maxActionLen)
		if p.Name == "exec" {
			if m := jsToolRe.FindStringSubmatch(p.Input); m != nil {
				e.Action = cut("exec "+m[1], maxActionLen)
				if c := jsCmdRe.FindStringSubmatch(p.Input); m[1] == "exec_command" && c != nil {
					if w := commandName(c[1]); w != "" {
						e.Action = cut("exec "+w, maxActionLen)
					}
				}
			}
		}
		return []HookEvent{e}
	}
	return nil
}

// codexCommand returns the shell command of a Codex exec: the script of
// ["/bin/zsh","-lc","<script>"], the joined argv, or the plain string.
func codexCommand(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var argv []string
	if json.Unmarshal(raw, &argv) != nil || len(argv) == 0 {
		return ""
	}
	if len(argv) >= 3 && (argv[1] == "-lc" || argv[1] == "-c") {
		return argv[len(argv)-1]
	}
	return strings.Join(argv, " ")
}
