package retro

import (
	"strings"
	"testing"
	"time"

	"baton/internal/state"
)

func insertAgentSession(t *testing.T, db *state.DB, tool, session string, lastSeen time.Time) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO agent_sessions (tool, session, state, state_since, last_seen) VALUES (?, ?, 'waiting', ?, ?)`,
		tool, session, lastSeen.UnixMilli(), lastSeen.UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

func insertBrainEvent(t *testing.T, db *state.DB, ts time.Time, tool, session, op, origin string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO brain_events (ts, tool, session, op, target, origin) VALUES (?, ?, ?, ?, 'n.md', ?)`,
		ts.UnixMilli(), tool, session, op, origin); err != nil {
		t.Fatal(err)
	}
}

func TestRetroBrainMetrics(t *testing.T) {
	f := newFixture(t)
	db := f.d.DB
	day := 24 * time.Hour
	// Current week: four sessions, three called brain_context (one of them is a Codex session
	// with the same id as a Claude session that did not). Writes: three by sessions, one by
	// baton itself (not counted). Two items done.
	insertAgentSession(t, db, "claude", "a", testNow.Add(-day))
	insertAgentSession(t, db, "claude", "b", testNow.Add(-2*day))
	insertAgentSession(t, db, "codex", "c", testNow.Add(-3*day))
	insertAgentSession(t, db, "claude", "c", testNow.Add(-3*day))
	insertBrainEvent(t, db, testNow.Add(-day), "claude", "a", "context", "session")
	insertBrainEvent(t, db, testNow.Add(-day), "claude", "a", "context", "session") // twice, counted once
	insertBrainEvent(t, db, testNow.Add(-2*day), "claude", "b", "context", "session")
	insertBrainEvent(t, db, testNow.Add(-3*day), "codex", "c", "context", "session")
	insertBrainEvent(t, db, testNow.Add(-day), "claude", "a", "write", "session")
	insertBrainEvent(t, db, testNow.Add(-day), "claude", "a", "write", "session")
	insertBrainEvent(t, db, testNow.Add(-2*day), "claude", "b", "write", "session")
	insertBrainEvent(t, db, testNow.Add(-day), "baton", "", "write", "baton")
	insertBrainEvent(t, db, testNow.Add(-day), "claude", "a", "read", "session")
	insertEvent(t, db, testNow.Add(-day), "item_moved", "p", "T-1 -> Done")
	insertEvent(t, db, testNow.Add(-day), "item_moved", "p", "T-2 -> Done")
	// Previous week: one session without context, a write but nothing done.
	insertAgentSession(t, db, "claude", "old", testNow.Add(-9*day))
	insertBrainEvent(t, db, testNow.Add(-9*day), "claude", "old", "write", "session")

	m, err := Compute(db, f.d.Prices, testNow, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		got, want float64
	}{
		{"context share", m.BrainContextShare, 0.75},
		{"writes per done", m.BrainWritesPerDone, 1.5},
		{"prev context share", m.Prev[0].BrainContextShare, 0},
		{"prev writes per done (no done)", m.Prev[0].BrainWritesPerDone, 0},
		{"empty week", m.Prev[3].BrainContextShare, 0},
	}
	for _, tc := range tests {
		if !approx(tc.got, tc.want) {
			t.Errorf("%s = %v, want %v", tc.name, tc.got, tc.want)
		}
	}

	rep := renderReport(Report{Date: "2026-12-20", Metrics: m})
	for _, want := range []string{"Brain context", "Brain writes/done", "| 75% | 1.50 |"} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q:\n%s", want, rep)
		}
	}
	p := BuildPrompt(m, nil, map[string]string{})
	for _, want := range []string{"brain_context_share", "brain_writes_per_done", "| 0.75 | 1.50 |"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
	for _, name := range []string{"brain_context_share", "brain_writes_per_done"} {
		if IsMetric(name) {
			t.Errorf("%s must not be a proposal metric (proposal metrics are lower-is-better)", name)
		}
	}
}
