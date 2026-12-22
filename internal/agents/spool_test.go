package agents

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/state"
)

func openDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func spoolLines(t *testing.T, dataDir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dataDir, "hooks", "spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func TestAppendHookSanitises(t *testing.T) {
	long := strings.Repeat("x", 400)
	tests := []struct {
		name       string
		event      string
		payload    string
		wantAction string
		wantTarget string
		secrets    []string
	}{
		{
			name:  "write drops content and prompt",
			event: "PreToolUse",
			payload: `{"session_id":"s1","cwd":"/x","hook_event_name":"PreToolUse","tool_name":"Write",
				"tool_input":{"file_path":"/x/private/dir/notes.md","content":"TOPSECRET"},"prompt":"PROMPTTEXT",
				"transcript_path":"/t/s1.jsonl","permission_mode":"auto"}`,
			wantAction: "Write notes.md",
			secrets:    []string{"TOPSECRET", "PROMPTTEXT", "private/dir", "permission_mode"},
		},
		{
			name:       "bash keeps first word, skips env assignments",
			event:      "PreToolUse",
			payload:    `{"session_id":"s1","cwd":"/x","tool_name":"Bash","tool_input":{"command":"GH_TOKEN=abc123 FOO=1 /usr/bin/git push origin main","description":"push it"}}`,
			wantAction: "Bash git",
			secrets:    []string{"abc123", "origin", "push it"},
		},
		{
			name:       "brain search keeps scope only",
			event:      "PreToolUse",
			payload:    `{"session_id":"s1","cwd":"/x","tool_name":"mcp__brain__brain_search","tool_input":{"query":"PRIVATE QUERY","scope":"archive"}}`,
			wantAction: "mcp__brain__brain_search archive",
			wantTarget: "archive",
			secrets:    []string{"PRIVATE QUERY"},
		},
		{
			name:       "brain remember keeps path only",
			event:      "PreToolUse",
			payload:    `{"session_id":"s1","cwd":"/x","tool_name":"mcp__brain__brain_remember","tool_input":{"path":"02_Projects/Baton/Baton.md","content":"NOTE BODY","mode":"append_section"}}`,
			wantAction: "mcp__brain__brain_remember 02_Projects/Baton/Baton.md",
			wantTarget: "02_Projects/Baton/Baton.md",
			secrets:    []string{"NOTE BODY"},
		},
		{
			name:       "long command cut",
			event:      "PreToolUse",
			payload:    `{"session_id":"s1","cwd":"/x","tool_name":"Bash","tool_input":{"command":"` + long + ` arg"}}`,
			wantAction: ("Bash " + long)[:maxActionLen],
		},
		{
			name:    "notification keeps type, not message",
			event:   "Notification",
			payload: `{"session_id":"s1","cwd":"/x","hook_event_name":"Notification","message":"Claude needs your permission to use SECRETTOOL","notification_type":"permission_prompt"}`,
			secrets: []string{"SECRETTOOL"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := AppendHook(dir, tc.event, []byte(tc.payload)); err != nil {
				t.Fatal(err)
			}
			lines := spoolLines(t, dir)
			if len(lines) != 1 {
				t.Fatalf("lines = %d", len(lines))
			}
			line := lines[0]
			if len(line) >= 1024 {
				t.Errorf("line too long: %d", len(line))
			}
			for _, s := range tc.secrets {
				if strings.Contains(line, s) {
					t.Errorf("spool line leaks %q: %s", s, line)
				}
			}
			var rec struct {
				TS    int64             `json:"ts"`
				Event string            `json:"event"`
				P     map[string]string `json:"p"`
			}
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("decode %s: %v", line, err)
			}
			if rec.Event != tc.event || rec.TS == 0 || rec.P["session_id"] != "s1" {
				t.Errorf("record = %+v", rec)
			}
			if rec.P["action"] != tc.wantAction {
				t.Errorf("action = %q, want %q", rec.P["action"], tc.wantAction)
			}
			if rec.P["target"] != tc.wantTarget {
				t.Errorf("target = %q, want %q", rec.P["target"], tc.wantTarget)
			}
			if len(rec.P["action"]) > maxActionLen {
				t.Errorf("action longer than %d", maxActionLen)
			}
		})
	}
}

func TestAppendHookFileMode(t *testing.T) {
	dir := t.TempDir()
	if err := AppendHook(dir, "Stop", []byte(`{"session_id":"s"}`)); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, "hooks", "spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", fi.Mode().Perm())
	}
	if err := AppendHook(dir, "Stop", []byte(`not json`)); err == nil {
		t.Error("garbage payload accepted")
	}
}

func TestHookFast(t *testing.T) {
	dir := t.TempDir()
	payload := []byte(`{"session_id":"s1","cwd":"/x","tool_name":"Bash","tool_input":{"command":"go test ./..."}}`)
	ds := make([]time.Duration, 0, 100)
	for range 100 {
		start := time.Now()
		if err := AppendHook(dir, "PreToolUse", payload); err != nil {
			t.Fatal(err)
		}
		ds = append(ds, time.Since(start))
	}
	slices.Sort(ds)
	if med := ds[len(ds)/2]; med > 5*time.Millisecond {
		t.Fatalf("median AppendHook = %v, want < 5ms", med)
	}
}

func appendRaw(t *testing.T, dataDir, s string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dataDir, "hooks", "spool.jsonl"), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
}

func countRows(t *testing.T, db *state.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func sessionState(t *testing.T, db *state.DB, session string) (st, action string) {
	t.Helper()
	if err := db.QueryRow(`SELECT state, last_action FROM agent_sessions WHERE tool = 'claude' AND session = ?`, session).Scan(&st, &action); err != nil {
		t.Fatal(err)
	}
	return st, action
}

func TestSpoolIngestResumesAndRotates(t *testing.T) {
	db := openDB(t)
	dir := t.TempDir()
	resolve := func(string) (string, string) { return "p1", "" }
	hook := func(ev, payload string) {
		t.Helper()
		if err := AppendHook(dir, ev, []byte(payload)); err != nil {
			t.Fatal(err)
		}
	}
	// Nothing to ingest yet: no spool file.
	if n, err := IngestSpool(db, dir, resolve); err != nil || n != 0 {
		t.Fatalf("empty ingest = %d, %v", n, err)
	}
	// serve is down: events pile up and are ingested in order.
	hook("SessionStart", `{"session_id":"a"}`)
	hook("UserPromptSubmit", `{"session_id":"a","cwd":"/x","prompt":"hi"}`)
	hook("PreToolUse", `{"session_id":"a","cwd":"/x","tool_name":"mcp__brain__brain_context","tool_input":{}}`)
	hook("Stop", `{"session_id":"a","cwd":"/x"}`)
	n, err := IngestSpool(db, dir, resolve)
	if err != nil || n != 4 {
		t.Fatalf("first ingest = %d, %v", n, err)
	}
	if st, _ := sessionState(t, db, "a"); st != "waiting" {
		t.Fatalf("state after Stop = %q", st)
	}
	// Re-ingest without new lines: nothing applied, no duplicates.
	if n, err := IngestSpool(db, dir, resolve); err != nil || n != 0 {
		t.Fatalf("repeat ingest = %d, %v", n, err)
	}
	if c := countRows(t, db, `SELECT count(*) FROM brain_events`); c != 1 {
		t.Fatalf("brain events = %d, want 1", c)
	}
	// A half-written line is left for the next ingest; a garbage line is skipped.
	hook("UserPromptSubmit", `{"session_id":"a","cwd":"/x"}`)
	appendRaw(t, dir, "{not json}\n")
	appendRaw(t, dir, `{"ts":1,"event":"PreToolUse","p":{"session_id":"a","tool_name":"mcp__brain__brain_log"`)
	if n, err := IngestSpool(db, dir, resolve); err != nil || n != 1 {
		t.Fatalf("partial ingest = %d, %v", n, err)
	}
	appendRaw(t, dir, `,"action":"mcp__brain__brain_log"}}`+"\n")
	if n, err := IngestSpool(db, dir, resolve); err != nil || n != 1 {
		t.Fatalf("completed line ingest = %d, %v", n, err)
	}
	if c := countRows(t, db, `SELECT count(*) FROM brain_events`); c != 2 {
		t.Fatalf("brain events = %d, want 2", c)
	}

	// Rotation: over the limit after a full read, spool.jsonl moves to spool.1.jsonl.
	old := spoolMax
	spoolMax = 100
	t.Cleanup(func() { spoolMax = old })
	hook("Stop", `{"session_id":"a","cwd":"/x"}`)
	if n, err := IngestSpool(db, dir, resolve); err != nil || n != 1 {
		t.Fatalf("ingest before rotate = %d, %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "hooks", "spool.1.jsonl")); err != nil {
		t.Fatalf("not rotated: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "hooks", "spool.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("spool.jsonl still there: %v", err)
	}
	if got := getSetting(db, spoolOffsetKey); got != "0" {
		t.Fatalf("offset after rotate = %q", got)
	}
	hook("SessionEnd", `{"session_id":"a","cwd":"/x"}`)
	if n, err := IngestSpool(db, dir, resolve); err != nil || n != 1 {
		t.Fatalf("ingest after rotate = %d, %v", n, err)
	}
	if st, _ := sessionState(t, db, "a"); st != "ended" {
		t.Fatalf("state after SessionEnd = %q", st)
	}
	// A spool replaced by a shorter file (offset beyond its end) is read from the start.
	if err := setSetting(db, spoolOffsetKey, "999999"); err != nil {
		t.Fatal(err)
	}
	hook("SessionStart", `{"session_id":"b"}`)
	if n, err := IngestSpool(db, dir, resolve); err != nil || n < 1 {
		t.Fatalf("ingest after truncation = %d, %v", n, err)
	}
	if st, _ := sessionState(t, db, "b"); st != "waiting" {
		t.Fatalf("session b = %q", st)
	}
}

func TestSpoolLineHasNoNewlineInside(t *testing.T) {
	dir := t.TempDir()
	if err := AppendHook(dir, "PreToolUse", []byte(`{"session_id":"s\n1","cwd":"/x\ny","tool_name":"Bash","tool_input":{"command":"echo\nrm -rf /"}}`)); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "hooks", "spool.jsonl"))
	if bytes.Count(b, []byte("\n")) != 1 {
		t.Fatalf("spool has embedded newlines: %q", b)
	}
}
