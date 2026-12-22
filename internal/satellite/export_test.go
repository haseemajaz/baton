package satellite

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/usage"
)

// recSink records what an Exporter enqueues.
type recSink struct{ items []BatchItem }

func (r *recSink) Enqueue(kind string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	r.items = append(r.items, BatchItem{Kind: kind, Payload: b})
	return nil
}

func (r *recSink) take() []string {
	var out []string
	for _, it := range r.items {
		out = append(out, it.Kind)
	}
	r.items = nil
	sort.Strings(out)
	return out
}

// TestExporterQueuesOnlyChanges: the Mac exports new usage rows and brain
// events, changed sessions, and the projects, items, runs and gate results
// of its own (mac-homed) projects, each change once. Server-homed projects
// and work projects with uploads off send none of their content.
func TestExporterQueuesOnlyChanges(t *testing.T) {
	db := newDB(t)
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.Local)
	gamma := addProject(t, db, "gamma", "private")
	moved := addProject(t, db, "moved", "private")
	shop := addProject(t, db, "shop", "work")
	addItem(t, db, gamma, backlog.Item{Status: backlog.Ready, Title: "gamma item"})
	addItem(t, db, moved, backlog.Item{Status: backlog.Ready, Title: "moved item"})
	addItem(t, db, shop, backlog.Item{Status: backlog.Ready, Title: "Secret shop item"})
	homeOnServer(t, db, moved, "baton/moved")
	// History before the first export is not replayed.
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO usage (tool, session, msg_key, project_id, model, ts, input) VALUES ('claude','old','k0',?,'m',?,1)`, gamma.ID, now.Add(-48*time.Hour).Unix())
	exec(`INSERT INTO brain_events (ts, tool, session, project_id, op, target) VALUES (?, 'claude', 'old', ?, 'read', 'x.md')`, now.Add(-48*time.Hour).Unix(), gamma.ID)

	sink := &recSink{}
	x := &Exporter{DB: db, Sink: sink, Now: func() time.Time { return now }, Prices: func() (usage.Prices, error) { return usage.SeedPrices(), nil }}
	if err := x.Export(); err != nil {
		t.Fatal(err)
	}
	// Without a record of earlier exports (first run of this build), every
	// known project not sent now is withdrawn: the moved one as moved.
	var withdrawn []string
	for _, it := range sink.items {
		if it.Kind == KindWithdraw {
			withdrawn = append(withdrawn, string(it.Payload))
		}
	}
	if got := strings.Join(sink.take(), ","); got != "item,project,withdraw,withdraw" {
		t.Fatalf("first export = %s, want gamma's project and item, two withdraws", got)
	}
	if w := strings.Join(withdrawn, "\n"); !strings.Contains(w, `{"withdraw":"`+moved.ID+`","reason":"moved to the server","moved":true}`) ||
		!strings.Contains(w, `{"withdraw":"`+shop.ID+`","reason":"no longer sent"}`) {
		t.Fatalf("withdraws:\n%s", w)
	}

	exec(`INSERT INTO usage (tool, session, msg_key, project_id, model, ts, input) VALUES ('claude','s1','k1',?,'m',?,5)`, gamma.ID, now.Unix())
	exec(`INSERT INTO brain_events (ts, tool, session, project_id, op, target) VALUES (?, 'claude', 's1', ?, 'read', 'y.md')`, now.Unix(), gamma.ID)
	exec(`INSERT INTO agent_sessions (tool, session, project_id, model, state, state_since, last_action, last_seen, origin, cwd)
		VALUES ('claude','s1',?,'m','working',?,'Edit /Users/x/secret/file.go',?,'owner','/Users/x/secret')`, gamma.ID, now.UnixMilli(), now.UnixMilli())
	exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, usd, cap_usd)
		VALUES ('r-1', ?, 'T-1', 'claude', 'm', 's', 'baton/T-1-x', 'main', '/w', 'review', ?, 1, 3)`, gamma.ID, now.Unix())
	exec(`INSERT INTO gate_runs (ts, project_id, mode, check_name, ok, blocking, skipped) VALUES (?, ?, 'full', 'go-test', 1, 1, 0)`, now.Unix(), gamma.ID)
	exec(`INSERT INTO gate_runs (ts, project_id, mode, check_name, ok, blocking, skipped) VALUES (?, ?, 'full', 'go-test', 1, 1, 0)`, now.Unix(), shop.ID)
	if err := x.Export(); err != nil {
		t.Fatal(err)
	}
	items := append([]BatchItem(nil), sink.items...)
	if got := strings.Join(sink.take(), ","); got != "brain_event,gate,run,session,usage" {
		t.Fatalf("second export = %s", got)
	}
	for _, it := range items {
		if strings.Contains(string(it.Payload), "/Users/") || strings.Contains(string(it.Payload), "shop") {
			t.Errorf("%s payload leaks a path or a work name: %s", it.Kind, it.Payload)
		}
	}

	if err := x.Export(); err != nil {
		t.Fatal(err)
	}
	if got := sink.take(); len(got) != 0 {
		t.Fatalf("nothing changed, yet exported %v", got)
	}

	// Switching uploads on sends the work project's content.
	if err := SetUpload(db, testCfg, shop, true); err != nil {
		t.Fatal(err)
	}
	if err := x.Export(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(sink.take(), ","); got != "gate,item,project" {
		t.Fatalf("after upload on = %s", got)
	}
}

// A Mac whose [[roots]] no longer cover a tracked project keeps sending it: the exporter works from the
// registry, not from the roots, so nothing is withdrawn from the server (a withdrawal would drop the
// project there) and the project stays tracked.
func TestExporterKeepsProjectsOutsideTheConfiguredRoots(t *testing.T) {
	db := newDB(t)
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.Local)
	gamma := addProject(t, db, "gamma", "private")
	addItem(t, db, gamma, backlog.Item{Status: backlog.Ready, Title: "gamma item"})
	sink := &recSink{}
	x := &Exporter{DB: db, Sink: sink, Now: func() time.Time { return now },
		Cfg:    config.Config{Roots: []config.Root{{Path: t.TempDir(), Profile: "private"}}},
		Prices: func() (usage.Prices, error) { return usage.SeedPrices(), nil }}
	if err := x.Export(); err != nil {
		t.Fatal(err)
	}
	sink.take()
	for i := 0; i < 2; i++ {
		if err := x.Export(); err != nil {
			t.Fatal(err)
		}
		if got := sink.take(); len(got) != 0 {
			t.Fatalf("export %d sent %v (a withdraw would drop the project on the server)", i, got)
		}
	}
	got, err := projects.Get(db, gamma.ID)
	if err != nil || got.Track != projects.TrackTracked {
		t.Fatalf("project after export: %+v, %v", got, err)
	}
}
