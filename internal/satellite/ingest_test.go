package satellite

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// storeItems stores items as one batch would, through StoreBatchItem.
func storeItems(t *testing.T, e *serverEnv, items ...BatchItem) {
	t.Helper()
	tx, err := e.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, it := range items {
		if err := StoreBatchItem(tx, testWork, e.device, it, e.now); err != nil {
			t.Fatalf("store %s: %v", it.Kind, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func item(t *testing.T, kind string, v any) BatchItem {
	t.Helper()
	return BatchItem{Kind: kind, Payload: mustJSON(t, v)}
}

// TestStoreBatchItemKinds: the server keeps what the Mac sends: usage rows
// and brain events in its own tables (server-homed projects mapped to the
// server's id), everything else as the latest state per device and key.
func TestStoreBatchItemKinds(t *testing.T) {
	e := newServerEnv(t)
	// The Mac's project mac-1 was moved home: it is the server's project srv-1.
	if _, err := e.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES ('baton/gamma', ?, 'mac-1', 'srv-1')`, e.device); err != nil {
		t.Fatal(err)
	}
	ts := e.now.Add(-time.Minute).Unix()
	storeItems(t, e,
		item(t, KindUsage, UsagePayload{Tool: "claude", Session: "s1", MsgKey: "m1", ProjectID: "mac-1", Model: "claude-opus-5-5", TS: ts, Input: 10, Output: 20}),
		item(t, KindUsage, UsagePayload{Tool: "claude", Session: "s2", MsgKey: "m2", ProjectID: "mac-only", Model: "claude-opus-5-5", TS: ts, Input: 1}),
		item(t, KindBrainEvent, BrainEventPayload{TS: ts, Tool: "claude", Session: "s1", ProjectID: "mac-1", Op: "read", Target: "02_Projects/Baton/Baton.md"}),
		item(t, KindSession, SessionPayload{Tool: "claude", Session: "s1", ProjectID: "mac-1", Project: "gamma", Model: "claude-opus-5-5", State: "working", StateSince: ts, LastSeen: ts, Origin: "owner", USD: 0.5}),
		item(t, KindProject, ProjectPayload{ProjectID: "mac-2", Name: "shop", Profile: "work", Home: "local", Upload: true}),
		item(t, KindItem, ItemPayload{ProjectID: "mac-2", ID: "T-1", Title: "first", Status: "Ready"}),
		item(t, KindItem, ItemPayload{ProjectID: "mac-2", ID: "T-1", Title: "first, renamed", Status: "In progress"}),
		item(t, KindRun, RunPayload{ProjectID: "mac-2", ItemID: "T-1", RunID: "r-1", State: "review"}),
		item(t, KindGate, GatePayload{ProjectID: "mac-2", At: ts, Mode: "full", Passed: true}),
		item(t, KindTotals, TotalsPayload{ProjectID: "work-1", Project: "work-1", Day: "2026-12-18", USD: 3, Counts: map[string]int{"Ready": 2}}),
		BatchItem{Kind: KindItem, Payload: json.RawMessage(`{"project_id":`)}, // malformed: skipped, never blocks the queue
	)

	var n int
	var pid string
	if err := e.db.QueryRow(`SELECT COUNT(*), MIN(project_id) FROM usage WHERE msg_key = ? AND session = 's1'`, e.device+":m1").Scan(&n, &pid); err != nil || n != 1 || pid != "srv-1" {
		t.Fatalf("usage row: n=%d project=%q err=%v", n, pid, err)
	}
	if err := e.db.QueryRow(`SELECT project_id FROM usage WHERE msg_key = ?`, e.device+":m2").Scan(&pid); err != nil || pid != "" {
		t.Fatalf("a Mac-only project maps to no server project, got %q %v", pid, err)
	}
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM brain_events WHERE session = 's1' AND project_id = 'srv-1' AND op = 'read'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("brain events = %d %v", n, err)
	}
	kinds := satRows(t, e.db, e.device)
	want := "gate:mac-2 item:mac-2/T-1 project:mac-2 run:r-1 session:claude/s1 totals:work-1/2026-12-18"
	if kinds != want {
		t.Fatalf("sat_state rows = %q, want %q", kinds, want)
	}
	var payload string
	if err := e.db.QueryRow(`SELECT payload FROM sat_state WHERE kind = 'item'`).Scan(&payload); err != nil || !strings.Contains(payload, "renamed") {
		t.Fatalf("item keeps the latest version: %q %v", payload, err)
	}

	sess, err := MacSessions(e.db, e.now.Add(-time.Hour))
	if err != nil || len(sess) != 1 || sess[0].Device != "mac" || sess[0].Session != "s1" || sess[0].USD != 0.5 || sess[0].ProjectID != "srv-1" {
		t.Fatalf("MacSessions = %+v %v", sess, err)
	}
	if sess, _ := MacSessions(e.db, e.now.Add(time.Hour)); len(sess) != 0 {
		t.Fatalf("sessions older than since must be left out: %+v", sess)
	}
}

func satRows(t *testing.T, db interface {
	Query(string, ...any) (*sql.Rows, error)
}, device string) string {
	t.Helper()
	rows, err := db.Query(`SELECT kind || ':' || key FROM sat_state WHERE device = ? ORDER BY kind, key`, device)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

// TestServerStoresPushedBatches: with Ingest = StoreBatchItem a pushed
// work project with uploads off leaves only its totals on the server.
func TestServerStoresPushedBatches(t *testing.T) {
	e := newServerEnv(t)
	e.srv.Ingest = func(tx *sql.Tx, device string, it BatchItem) error {
		return StoreBatchItem(tx, testWork, device, it, e.now)
	}
	mac := newDB(t)
	shop := addProject(t, mac, "shop-backend", "work")
	c := newClient(t, mac, e.ts.URL, e.token)
	for _, it := range []struct {
		kind string
		p    any
	}{
		{KindProject, ProjectPayload{ProjectID: shop.ID, Name: "shop-backend", Profile: "work"}},
		{KindItem, ItemPayload{ProjectID: shop.ID, ID: "T-1", Title: "Secret shop feature"}},
		{KindSession, SessionPayload{Tool: "claude", Session: "s9", ProjectID: shop.ID, Project: "shop-backend"}},
		{KindUsage, UsagePayload{Tool: "claude", Session: "s9", MsgKey: "k", ProjectID: shop.ID, TS: e.now.Unix()}},
	} {
		if err := c.Outbox.Enqueue(it.kind, it.p); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Push(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := satRows(t, e.db, e.device); !strings.HasPrefix(got, "totals:work-1/") || strings.Contains(got, " ") {
		t.Fatalf("sat_state = %q, want only the totals of work-1", got)
	}
	var n int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM usage`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("usage rows of an upload-off work project reached the server: %d %v", n, err)
	}
}
