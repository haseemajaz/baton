package usage

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func agentClaudeLine(session, msgID string, in int) string {
	return `{"type":"assistant","sessionId":"` + session + `","cwd":"/srv/agent/work/r-1-aaaaaa/repo","timestamp":"2026-12-10T10:00:00.000Z","uuid":"u-` + msgID +
		`","message":{"id":"` + msgID + `","model":"claude-sonnet-5-5","usage":{"input_tokens":` + itoa(in) + `,"output_tokens":1,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}` + "\n"
}

func itoa(n int) string { return strconv.Itoa(n) }

func writeLog(t *testing.T, p, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The server role's run logs are written by the agent user: only runs Baton
// knows count, a Claude run only with its own session, every key is scoped
// to the run (an agent cannot replace a row of another source), and links,
// FIFOs and other non-regular files are skipped without blocking.
func TestIngestRunLogs(t *testing.T) {
	db := openDB(t)
	for _, r := range [][3]string{{"r-1-aaaaaa", "claude", "s-run"}, {"r-2-bbbbbb", "codex", ""}} {
		if _, err := db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, session, state, started)
			VALUES (?, 'p', 'T-1', ?, 'm', 's', 'baton/x', 'main', '/srv/agent/work/x/repo', ?, 'running', 1)`, r[0], r[1], r[2]); err != nil {
			t.Fatal(err)
		}
	}
	home := t.TempDir()
	// Baton's own session first: an agent's line with the same message id must not replace it.
	own := filepath.Join(home, "own")
	writeLog(t, filepath.Join(own, "p", "s-own.jsonl"), agentClaudeLine("s-own", "msg_SHARED", 100))
	if _, err := Ingest(context.Background(), db, Sources{ClaudeDir: own}, nil); err != nil {
		t.Fatal(err)
	}

	logs := filepath.Join(home, "logs")
	writeLog(t, filepath.Join(logs, "r-1-aaaaaa", "claude", "p", "s-run.jsonl"),
		agentClaudeLine("s-run", "msg_A", 7)+agentClaudeLine("s-other", "msg_FORGED", 9000)+agentClaudeLine("s-run", "msg_SHARED", 1))
	writeLog(t, filepath.Join(logs, "r-9-ffffff", "claude", "p", "s-x.jsonl"), agentClaudeLine("s-x", "msg_UNKNOWN", 5000))
	cx, err := os.ReadFile(filepath.Join("testdata", "codex.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	writeLog(t, filepath.Join(logs, "r-2-bbbbbb", "codex", "2026", "12", "11", "rollout-2026-12-11T09-00-00-cx-1.jsonl"), string(cx))
	// A link to a file the agent may not read for Baton, and a FIFO that would block a plain open.
	secret := filepath.Join(home, "secret.jsonl")
	writeLog(t, secret, agentClaudeLine("s-run", "msg_LINKED", 7000))
	if err := os.Symlink(secret, filepath.Join(logs, "r-1-aaaaaa", "claude", "p", "link.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(logs, "r-1-aaaaaa", "claude", "p", "fifo.jsonl"), 0o644); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := Ingest(context.Background(), db, Sources{RunLogs: logs}, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("ingest blocked on a FIFO")
	}

	inputs := map[string]int64{}
	rows, err := db.Query(`SELECT session, msg_key, input FROM usage`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var s, k string
		var in int64
		if err := rows.Scan(&s, &k, &in); err != nil {
			t.Fatal(err)
		}
		inputs[s+" "+k] = in
	}
	if inputs["s-own msg_SHARED"] != 100 {
		t.Fatalf("Baton's own row was replaced: %v", inputs)
	}
	if inputs["s-run run:r-1-aaaaaa:msg_A"] != 7 || inputs["s-run run:r-1-aaaaaa:msg_SHARED"] != 1 {
		t.Fatalf("the run's usage is missing or unscoped: %v", inputs)
	}
	for k := range inputs {
		switch k {
		case "s-other run:r-1-aaaaaa:msg_FORGED", "s-x run:r-9-ffffff:msg_UNKNOWN", "s-x msg_UNKNOWN":
			t.Fatalf("usage of another session or an unknown run counted: %s", k)
		case "s-run run:r-1-aaaaaa:msg_LINKED", "s-run msg_LINKED":
			t.Fatal("a symlinked log was followed")
		}
	}
	codex := 0
	for k := range inputs {
		if len(k) > 4 && k[:4] == "cx-1" {
			if want := "cx-1 run:r-2-bbbbbb:"; len(k) < len(want) || k[:len(want)] != want {
				t.Fatalf("codex key not scoped to the run: %s", k)
			}
			codex++
		}
	}
	if codex == 0 {
		t.Fatalf("the codex run's usage is missing: %v", inputs)
	}
}
