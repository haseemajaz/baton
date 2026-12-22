package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// TestRunHistory: GET /api/runs merges this machine's runs with the runs a
// satellite reported (newest first) and lists its totals-only days.
func TestRunHistory(t *testing.T) {
	s, p := newServer(t)
	now := time.Now()
	s.Now = func() time.Time { return now }
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, ended, usd, reason, gates)
		VALUES ('r-own', ?, 'T-1', 'claude', 'sonnet', 's', 'agent/T-1', 'main', '/wt', 'failed', ?, ?, 0.5, 'gates failed', 'FAIL x')`,
		p.ID, now.Add(-2*time.Hour).Unix(), now.Add(-time.Hour).Unix())
	exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, usd)
		VALUES ('r-old', ?, 'T-2', 'claude', 'sonnet', 's', 'agent/T-2', 'main', '/wt', 'merged', ?, 1)`, p.ID, now.AddDate(0, 0, -40).Unix())
	exec(`INSERT INTO devices (id, name, token_hash, created) VALUES ('d1', 'mac', 'h', 0)`)
	mac := fmt.Sprintf(`{"project_id":"local-1","project":"gamma","item_id":"T-3","run_id":"r-mac","tool":"codex","model":"gpt-5","size":"m","branch":"agent/T-3","gates":"passed","state":"merged","started":%d,"ended":%d,"usd":2}`,
		now.Add(-time.Hour).Unix(), now.Unix())
	// A run shows with its project's row (not a work project with uploads off).
	exec(`INSERT INTO sat_state (device, kind, key, payload, updated) VALUES ('d1', 'project', 'local-1', ?, 0)`,
		`{"project_id":"local-1","name":"gamma","profile":"private","home":"mac","upload":false}`)
	exec(`INSERT INTO sat_state (device, kind, key, payload, updated) VALUES ('d1', 'run', 'r-mac', ?, 0)`, mac)
	exec(`INSERT INTO sat_state (device, kind, key, payload, updated) VALUES ('d1', 'totals', 'yonder-1/x', ?, 0)`,
		`{"project_id":"yonder-1","project":"yonder-1","day":"`+now.AddDate(0, 0, -1).Format("2006-01-02")+`","usd":3,"counts":{},"runs":2,"run_usd":1.5}`)

	rec := do(t, s.Handler(), "GET", "/api/runs?since=30d", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var v struct {
		Runs   []historyRunJSON   `json:"runs"`
		Totals []historyTotalJSON `json:"totals"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Runs) != 2 || v.Runs[0].ID != "r-mac" || v.Runs[1].ID != "r-own" {
		t.Fatalf("runs = %+v", v.Runs)
	}
	if m := v.Runs[0]; m.Device != "mac" || m.Project != "gamma" || m.Size != "m" || m.Gates != "passed" || m.Ended == nil {
		t.Fatalf("satellite run = %+v", m)
	}
	if o := v.Runs[1]; o.Device != "" || o.Project != "alpha" || o.Gates != "failed" {
		t.Fatalf("own run = %+v", o)
	}
	if len(v.Totals) != 1 || v.Totals[0].Runs != 2 || v.Totals[0].Device != "mac" {
		t.Fatalf("totals = %+v", v.Totals)
	}

	for _, tc := range []struct {
		path string
		code int
		n    int
	}{
		{"/api/runs?limit=1", 200, 1},
		{"/api/runs?since=60d", 200, 3},
		{"/api/runs?limit=0", 400, 0},
		{"/api/runs?limit=5000", 400, 0},
		{"/api/runs?since=forever", 400, 0},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rec := do(t, s.Handler(), "GET", tc.path, "")
			if rec.Code != tc.code {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if tc.code != 200 {
				return
			}
			var v struct {
				Runs []historyRunJSON `json:"runs"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || len(v.Runs) != tc.n {
				t.Fatalf("runs = %d, want %d (%v)", len(v.Runs), tc.n, err)
			}
		})
	}
}

// TestLiveSkipsReplayedBrainEvents: brain events older than an hour (a
// satellite's backfill) are not mirrored into the activity feed.
func TestLiveSkipsReplayedBrainEvents(t *testing.T) {
	s, _ := newServer(t)
	now := time.Now()
	l := &Live{DB: s.DB, Now: func() time.Time { return now }}
	if err := l.Sync(); err != nil { // primes
		t.Fatal(err)
	}
	for _, e := range []struct {
		ts     time.Time
		target string
	}{{now.Add(-2 * time.Hour), "old.md"}, {now, "new.md"}} {
		if _, err := s.DB.Exec(`INSERT INTO brain_events (ts, tool, session, op, target) VALUES (?, 'claude', 's', 'read', ?)`,
			e.ts.UnixMilli(), e.target); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Sync(); err != nil {
		t.Fatal(err)
	}
	var texts []string
	rows, err := s.DB.Query(`SELECT text FROM events WHERE kind = 'brain' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var x string
		if err := rows.Scan(&x); err != nil {
			t.Fatal(err)
		}
		texts = append(texts, x)
	}
	if len(texts) != 1 || texts[0] != "read new.md" {
		t.Fatalf("brain activity = %v, want only the new event", texts)
	}
}
