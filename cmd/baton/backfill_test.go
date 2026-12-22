package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/satellite"
)

// TestSatelliteBackfillE2E: `baton satellite backfill` through Cloudflare
// Access and the real batch endpoint: the dry run queues nothing, the
// backfill stores the Mac's history on the server once (a second run adds
// nothing), and the work project with uploads off leaves only totals.
func TestSatelliteBackfillE2E(t *testing.T) {
	x := newE2E(t)
	mac, srv := x.macEnv.db, x.srvEnv.db
	day1 := time.Now().AddDate(0, 0, -10) // runs before the live export's 7-day window
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := mac.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for i, pid := range []string{x.gamma.ID, x.gamma.ID, x.shop.ID, ""} {
		exec(`INSERT INTO usage (tool, session, msg_key, project_id, model, ts, input) VALUES ('claude', 's', ?, ?, 'claude-sonnet-4', ?, 10)`,
			"bk"+string(rune('a'+i)), pid, day1.Unix())
	}
	exec(`INSERT INTO brain_events (ts, tool, session, project_id, op, target) VALUES (?, 'claude', 's', ?, 'read', 'n.md')`, day1.UnixMilli(), x.gamma.ID)
	exec(`INSERT INTO brain_events (ts, tool, session, project_id, op, target) VALUES (?, 'claude', 's', ?, 'read', 'shop.md')`, day1.UnixMilli(), x.shop.ID)
	for _, r := range [][2]string{{"rb1", x.gamma.ID}, {"rb2", x.shop.ID}} {
		exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, ended, usd)
			VALUES (?, ?, 'T-1', 'claude', 'sonnet', 'm', 'agent/T-1', 'main', '/wt', 'merged', ?, ?, 1.25)`, r[0], r[1], day1.Unix(), day1.Add(time.Hour).Unix())
	}
	count := func(q string) int {
		t.Helper()
		var n int
		if err := srv.QueryRow(q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	snapshot := func() [4]int {
		return [4]int{
			count(`SELECT COUNT(*) FROM usage WHERE msg_key LIKE '%:bk%'`),
			count(`SELECT COUNT(*) FROM brain_events WHERE target IN ('n.md', 'shop.md')`),
			count(`SELECT COUNT(*) FROM sat_state WHERE kind = 'run' AND key LIKE 'rb%'`),
			count(`SELECT COUNT(*) FROM sat_state WHERE kind = 'totals' AND json_extract(payload, '$.day') = '` + day1.Format("2006-01-02") + `'`),
		}
	}

	var out bytes.Buffer
	if code := runBackfill(x.ctx, x.macEnv, x.mac.client, true, time.Time{}, &out); code != 0 {
		t.Fatalf("dry run exit %d:\n%s", code, out.String())
	}
	for _, want := range []string{"ready for a backfill", "backfill (dry run) of all history", "usage", "work-totals"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("dry run output lacks %q:\n%s", want, out.String())
		}
	}
	if n, _ := x.mac.client.Outbox.Len(); n != 0 || snapshot() != [4]int{} {
		t.Fatalf("dry run queued %d items or reached the server %v", n, snapshot())
	}

	want := [4]int{3, 1, 1, 1} // gamma 2 + no project 1; gamma's event; gamma's run; shop's day totals
	for round := 1; round <= 2; round++ {
		out.Reset()
		if code := runBackfill(x.ctx, x.macEnv, x.mac.client, false, time.Time{}, &out); code != 0 {
			t.Fatalf("round %d exit %d:\n%s", round, code, out.String())
		}
		if got := snapshot(); got != want {
			t.Fatalf("round %d: server has %v, want %v\n%s", round, got, want, out.String())
		}
	}
	if !strings.Contains(out.String(), "previous backfill") || !strings.Contains(out.String(), "outbox has 0 items") {
		t.Fatalf("second run output:\n%s", out.String())
	}
	if n := count(`SELECT COUNT(*) FROM sat_state WHERE payload LIKE '%` + x.shop.ID + `%' OR payload LIKE '%"shop"%'`); n != 0 {
		t.Fatalf("the work project's id or name reached the server in %d rows", n)
	}
	// The server shows a Mac run with its project's row, which the Mac's
	// exporter sends.
	if err := x.mac.exporter.Export(); err != nil {
		t.Fatal(err)
	}
	if err := x.mac.client.Push(x.ctx); err != nil {
		t.Fatal(err)
	}
	runs, err := satellite.MacRuns(srv, config.Config{WorkProfileName: "work"}, day1.Add(-time.Hour))
	if err != nil || len(runs) != 1 || runs[0].Project != "gamma" || runs[0].Size != "m" {
		t.Fatalf("server runs = %+v, %v", runs, err)
	}
}
