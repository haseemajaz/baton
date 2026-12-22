package satellite

import (
	"encoding/json"
	"testing"
	"time"

	"baton/internal/dispatch"
	"baton/internal/usage"
)

// A run in review stays exported however old it is, and a verdict given long after it ended still
// reaches the server; an old run nobody touched is not sent (T-85).
func TestExporterSendsALateVerdict(t *testing.T) {
	db := newDB(t)
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.Local)
	gamma := addProject(t, db, "gamma", "private")
	old := now.AddDate(0, 0, -20).Unix()
	for id, st := range map[string]string{"r-review": "review", "r-old": "merged"} {
		if _, err := db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, ended)
			VALUES (?, ?, 'T-1', 'claude', 'm', 's', 'b', 'main', '', ?, ?, ?)`, id, gamma.ID, st, old, old+60); err != nil {
			t.Fatal(err)
		}
	}
	sink := &recSink{}
	newExporter := func() *Exporter {
		return &Exporter{DB: db, Sink: sink, Now: func() time.Time { return now }, Prices: func() (usage.Prices, error) { return usage.SeedPrices(), nil }}
	}
	x := newExporter()
	export := func(want string) {
		t.Helper()
		if err := x.Export(); err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, it := range sink.items {
			if it.Kind == KindRun {
				var r RunPayload
				if err := json.Unmarshal(it.Payload, &r); err != nil {
					t.Fatal(err)
				}
				got += r.RunID + "=" + r.State + " "
			}
		}
		sink.items = nil
		if got != want {
			t.Fatalf("exported %q, want %q", got, want)
		}
	}
	export("r-review=review ")
	export("") // unchanged: not sent again
	if err := dispatch.SetRunState(db, "r-review", dispatch.StateMerged, now); err != nil {
		t.Fatal(err)
	}
	x = newExporter() // the Mac restarted before the next export
	export("r-review=merged ")
	now = now.AddDate(0, 0, 8)
	x = newExporter()
	export("") // the window after the last change is over
}
