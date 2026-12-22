package agents

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"baton/internal/state"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeAt(t *testing.T, path string, b []byte, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func codexSession(t *testing.T, db *state.DB, session string) (st, action, model, proj string) {
	t.Helper()
	err := db.QueryRow(`SELECT state, last_action, model, project_id FROM agent_sessions WHERE tool = 'codex' AND session = ?`, session).
		Scan(&st, &action, &model, &proj)
	if err != nil {
		t.Fatal(err)
	}
	return
}

func TestIngestCodexFixture(t *testing.T) {
	db := openDB(t)
	codexDir := t.TempDir()
	now := time.Date(2026, 12, 18, 10, 5, 0, 0, time.UTC)
	resolve := func(cwd string) (string, string) {
		if cwd == "/proj/alpha" {
			return "pa", ""
		}
		return "", ""
	}
	part1, part2 := readFixture(t, "codex_part1.jsonl"), readFixture(t, "codex_part2.jsonl")
	path := filepath.Join(codexDir, "2026", "12", "18", "rollout-2026-12-18T10-00-00-01a2-codex-sess-0001.jsonl")
	// Half of the last line is still being written.
	cut := bytes.Index(part2, []byte("\n")) + 1
	writeAt(t, path, append(append(append([]byte(nil), part1...), part2[:cut]...), part2[cut:cut+20]...), now)

	if err := IngestCodex(db, codexDir, resolve, now); err != nil {
		t.Fatal(err)
	}
	st, action, model, proj := codexSession(t, db, "01a2-codex-sess-0001")
	if st != "working" || action != "apply_patch" || model != "gpt-5.5-codex" || proj != "pa" {
		t.Fatalf("after part 1: %q %q %q %q", st, action, model, proj)
	}
	// The whole file again (incl. the now complete last line): only new lines apply.
	writeAt(t, path, append(append([]byte(nil), part1...), part2...), now)
	if err := IngestCodex(db, codexDir, resolve, now); err != nil {
		t.Fatal(err)
	}
	if st, _, _, _ := codexSession(t, db, "01a2-codex-sess-0001"); st != "waiting" {
		t.Fatalf("after task_complete: %q", st)
	}
	// Brain events from both MCP event shapes; targets only, never queries or content.
	rows, err := db.Query(`SELECT tool, session, project_id, op, target FROM brain_events ORDER BY ts`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var tl, sess, p, op, target string
		if err := rows.Scan(&tl, &sess, &p, &op, &target); err != nil {
			t.Fatal(err)
		}
		got = append(got, strings.Join([]string{tl, sess, p, op, target}, "|"))
	}
	_ = rows.Close()
	want := []string{
		"codex|01a2-codex-sess-0001|pa|read|02_Projects/Alpha/Alpha.md",
		"codex|01a2-codex-sess-0001|pa|search|archive",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("brain events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if n := countRows(t, db, `SELECT count(*) FROM events WHERE kind = 'edit' AND text = 'codex session 01a2-cod'`); n != 1 {
		t.Fatalf("edit events = %d", n)
	}
	assertNoSecrets(t, db)

	// Codex compresses the finished rollout: same stream, new name; nothing is applied twice.
	var zbuf bytes.Buffer
	enc, err := zstd.NewWriter(&zbuf)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = enc.Write(append(append([]byte(nil), part1...), part2...))
	_ = enc.Close()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeAt(t, path+".zst", zbuf.Bytes(), now)
	if err := IngestCodex(db, codexDir, resolve, now); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, db, `SELECT count(*) FROM brain_events`); n != 2 {
		t.Fatalf("brain events after compression = %d, want 2", n)
	}
}

func TestIngestCodexSkipsOldAndSymlinks(t *testing.T) {
	db := openDB(t)
	codexDir := t.TempDir()
	other := t.TempDir()
	now := time.Date(2026, 12, 18, 10, 5, 0, 0, time.UTC)
	full := append(readFixture(t, "codex_part1.jsonl"), readFixture(t, "codex_part2.jsonl")...)
	writeAt(t, filepath.Join(codexDir, "2026", "12", "17", "rollout-old.jsonl"), full, now.Add(-3*time.Hour))
	writeAt(t, filepath.Join(other, "rollout-linked.jsonl"), full, now)
	if err := os.Symlink(other, filepath.Join(codexDir, "2026", "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "rollout-linked.jsonl"), filepath.Join(codexDir, "2026", "rollout-link.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := IngestCodex(db, codexDir, func(string) (string, string) { return "", "" }, now); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, db, `SELECT count(*) FROM agent_sessions`); n != 0 {
		t.Fatalf("sessions from old or linked files = %d", n)
	}
	// A missing codex dir is not an error.
	if err := IngestCodex(db, filepath.Join(codexDir, "nope"), func(string) (string, string) { return "", "" }, now); err != nil {
		t.Fatal(err)
	}
}

func assertNoSecrets(t *testing.T, db *state.DB) {
	t.Helper()
	for _, q := range []string{
		`SELECT coalesce(group_concat(last_action || cwd || model, ' '), '') FROM agent_sessions`,
		`SELECT coalesce(group_concat(target, ' '), '') FROM brain_events`,
		`SELECT coalesce(group_concat(text, ' '), '') FROM events`,
		`SELECT coalesce(group_concat(value, ' '), '') FROM settings`,
	} {
		var s string
		if err := db.QueryRow(q).Scan(&s); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(s, "SECRET") || strings.Contains(s, "abc123") {
			t.Errorf("stored secret text: %s", s)
		}
	}
}

func TestCodexAction(t *testing.T) {
	tests := []struct {
		name, line, want string
	}{
		{"exec list", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","command":["/bin/zsh","-lc","FOO=1 rg x"]}}}`, "exec rg"},
		{"exec string", `{"type":"event_msg","payload":{"type":"exec_command_begin","command":"git status"}}`, "exec git"},
		{"code mode", `{"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","input":"const r = await tools.exec_command({cmd:\"go test ./...\"})"}}`, "exec go"},
		{"code mode tool", `{"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","input":"await tools.mcp__baton__backlog_list({})"}}`, "exec mcp__baton__backlog_list"},
		{"function", `{"type":"response_item","payload":{"type":"function_call","name":"wait","arguments":"{}"}}`, "wait"},
		{"old shell", `{"type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"{\"command\":[\"bash\",\"-lc\",\"X=1 make check\"]}"}}`, "exec make"},
		{"old exec_command", `{"type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"rg -n foo\"}"}}`, "exec rg"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			evs := codexLineEvents([]byte(tc.line), &codexTail{Session: "s"}, time.Time{})
			if len(evs) != 1 || evs[0].Action != tc.want {
				t.Fatalf("events = %+v, want action %q", evs, tc.want)
			}
		})
	}
}

// TestIngestCodexSeeksPastIngestedPart: a second pass starts at the stored
// offset without reading the part already ingested. The ingested part here
// is a 1 TiB hole (sparse file): reading it would take minutes, seeking past
// it takes nothing, and only the appended lines are applied.
func TestIngestCodexSeeksPastIngestedPart(t *testing.T) {
	db := openDB(t)
	codexDir := t.TempDir()
	now := time.Date(2026, 12, 18, 10, 5, 0, 0, time.UTC)
	resolve := func(string) (string, string) { return "pa", "" }
	part1, part2 := readFixture(t, "codex_part1.jsonl"), readFixture(t, "codex_part2.jsonl")
	path := filepath.Join(codexDir, "rollout-2026-12-18T10-00-00-01a2-codex-sess-0001.jsonl")
	writeAt(t, path, part1, now)
	if err := IngestCodex(db, codexDir, resolve, now); err != nil {
		t.Fatal(err)
	}
	if st, _, _, _ := codexSession(t, db, "01a2-codex-sess-0001"); st != "working" {
		t.Fatalf("after part 1: %q", st)
	}

	// Pretend the first pass consumed a huge prefix, then append part 2 after it.
	const hole = int64(1) << 40
	key := codexTailKey + path
	var tail codexTail
	if err := json.Unmarshal([]byte(getSetting(db, key)), &tail); err != nil || tail.Off != int64(len(part1)) {
		t.Fatalf("tail after part 1 = %+v (%v)", tail, err)
	}
	tail.Off = hole
	b, _ := json.Marshal(tail)
	if err := setSetting(db, key, string(b)); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(part2, hole); err != nil {
		_ = f.Close()
		t.Skipf("file system without sparse files: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- IngestCodex(db, codexDir, resolve, later) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("second pass read the already ingested part instead of seeking past it")
	}
	if st, _, _, _ := codexSession(t, db, "01a2-codex-sess-0001"); st != "waiting" {
		t.Fatalf("after appended part 2: %q", st)
	}
	if err := json.Unmarshal([]byte(getSetting(db, key)), &tail); err != nil || tail.Off != hole+int64(len(part2)) {
		t.Fatalf("tail after part 2 = %+v (%v)", tail, err)
	}
}

// The server role's run logs (<agent home>/logs/<run>/codex): only Codex
// runs Baton knows are read; another run id's dir and a Claude run's are not.
func TestIngestCodexRuns(t *testing.T) {
	db := openDB(t)
	logs := t.TempDir()
	now := time.Date(2026, 12, 18, 10, 5, 0, 0, time.UTC)
	for _, r := range [][2]string{{"r-1-aaaaaa", "codex"}, {"r-2-bbbbbb", "claude"}} {
		if _, err := db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, session, state, started)
			VALUES (?, 'p', 'T-1', ?, 'm', 's', 'baton/x', 'main', '/proj/alpha', '', 'running', ?)`, r[0], r[1], now.Add(-6*time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	full := append(readFixture(t, "codex_part1.jsonl"), readFixture(t, "codex_part2.jsonl")...)
	name := "rollout-2026-12-18T10-00-00-01a2-codex-sess-0001.jsonl"
	for _, id := range []string{"r-2-bbbbbb", "r-9-ffffff"} {
		writeAt(t, filepath.Join(logs, id, "codex", "2026", "12", "18", name), full, now)
	}
	resolve := func(string) (string, string) { return "", "" }
	if err := IngestCodexRuns(db, logs, resolve, now); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, db, `SELECT count(*) FROM agent_sessions`); n != 0 {
		t.Fatalf("sessions from unknown or Claude runs = %d", n)
	}
	writeAt(t, filepath.Join(logs, "r-1-aaaaaa", "codex", "2026", "12", "18", name), full, now)
	if err := IngestCodexRuns(db, logs, resolve, now); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, db, `SELECT count(*) FROM agent_sessions`); n != 1 {
		t.Fatalf("sessions from the known Codex run = %d, want 1", n)
	}
	// A missing logs dir is not an error.
	if err := IngestCodexRuns(db, filepath.Join(logs, "nope"), resolve, now); err != nil {
		t.Fatal(err)
	}
}

// rollout is a minimal Codex rollout whose session started at start in cwd.
func rollout(session string, start time.Time, cwd string) []byte {
	ts := start.UTC().Format(time.RFC3339Nano)
	return []byte(`{"timestamp":"` + ts + `","type":"session_meta","payload":{"id":"` + session + `","timestamp":"` + ts + `","cwd":"` + cwd + `"}}` + "\n" +
		`{"timestamp":"` + ts + `","type":"event_msg","payload":{"type":"task_started"}}` + "\n")
}

// IngestCodexRuns attributes only rollouts the run started (session start in
// the run's window, cwd in its worktree) and stops walking a run once it is
// finished and was read after it ended.
func TestIngestCodexRunsWindowAndDone(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 30, 0, 0, time.UTC)
	started := now.Add(-20 * time.Minute) // 10:10
	ended := now.Add(-10 * time.Minute)   // 10:20
	const wt = "/agent/work/r-1-aaaaaa/repo"
	sessions := func(db *state.DB) int { return countRows(t, db, `SELECT count(*) FROM agent_sessions`) }
	for _, tc := range []struct {
		name  string
		state string
		start time.Time
		cwd   string
		want  int
	}{
		{"running run, rollout inside", "running", started.Add(time.Minute), wt, 1},
		{"subdirectory of the worktree", "running", started.Add(time.Minute), wt + "/sub", 1},
		{"finished run, rollout inside", "review", started.Add(time.Minute), wt, 1},
		{"started before the run", "running", started.Add(-time.Hour), wt, 0},
		{"started after the run ended", "review", ended.Add(time.Hour), wt, 0},
		{"another cwd", "running", started.Add(time.Minute), "/proj/other", 0},
		{"cwd merely shares the prefix", "running", started.Add(time.Minute), wt + "-2", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openDB(t)
			logs := t.TempDir()
			e := int64(0)
			if tc.state != "running" {
				e = ended.Unix()
			}
			if _, err := db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, session, state, started, ended)
				VALUES ('r-1-aaaaaa', 'p', 'T-1', 'codex', 'm', 's', 'baton/x', 'main', ?, '', ?, ?, ?)`, wt, tc.state, started.Unix(), e); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(logs, "r-1-aaaaaa", "codex", "2026", "12", "18", "rollout-2026-12-18T10-12-00-sess-x.jsonl")
			writeAt(t, path, rollout("sess-x", tc.start, tc.cwd), now)
			if err := IngestCodexRuns(db, logs, func(string) (string, string) { return "", "" }, now); err != nil {
				t.Fatal(err)
			}
			if n := sessions(db); n != tc.want {
				t.Fatalf("sessions = %d, want %d", n, tc.want)
			}
		})
	}

	t.Run("done run is not walked again", func(t *testing.T) {
		db := openDB(t)
		logs := t.TempDir()
		if _, err := db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, session, state, started, ended)
			VALUES ('r-1-aaaaaa', 'p', 'T-1', 'codex', 'm', 's', 'baton/x', 'main', ?, '', 'running', ?, 0)`, wt, started.Unix()); err != nil {
			t.Fatal(err)
		}
		resolve := func(string) (string, string) { return "", "" }
		dir := filepath.Join(logs, "r-1-aaaaaa", "codex")
		add := func(session string) {
			writeAt(t, filepath.Join(dir, "rollout-2026-12-18T10-12-00-"+session+".jsonl"), rollout(session, started.Add(time.Minute), wt), now)
		}
		add("s1")
		if err := IngestCodexRuns(db, logs, resolve, now); err != nil {
			t.Fatal(err)
		}
		add("s2") // still running: walked and read on every pass
		if err := IngestCodexRuns(db, logs, resolve, now); err != nil {
			t.Fatal(err)
		}
		if n := sessions(db); n != 2 {
			t.Fatalf("running run: sessions = %d, want 2", n)
		}
		if _, err := db.Exec(`UPDATE runs SET state = 'review', ended = ?`, ended.Unix()); err != nil {
			t.Fatal(err)
		}
		add("s3")
		if err := IngestCodexRuns(db, logs, resolve, now); err != nil { // the pass after the end
			t.Fatal(err)
		}
		if n := sessions(db); n != 3 {
			t.Fatalf("pass after the end: sessions = %d, want 3", n)
		}
		add("s4")
		if err := IngestCodexRuns(db, logs, resolve, now); err != nil {
			t.Fatal(err)
		}
		if n := sessions(db); n != 3 {
			t.Fatalf("done run was walked again: sessions = %d, want 3", n)
		}
		if getSetting(db, codexRunDoneKey+"r-1-aaaaaa") == "" {
			t.Fatal("run not marked done")
		}
	})
}
