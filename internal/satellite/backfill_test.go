package satellite

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"baton/internal/state"
	"baton/internal/usage"
)

// backfillFixture is a Mac with history in every class and a server.
type backfillFixture struct {
	mac              *state.DB
	srv              *serverEnv
	client           *Client
	now              time.Time
	gamma, secret    string // private; work with uploads off
	open, moved      string // work with uploads on; private, server-homed
	d1, d2, old      time.Time
	legacyBrainEvent BrainEventPayload
}

func newBackfillFixture(t *testing.T) *backfillFixture {
	t.Helper()
	f := &backfillFixture{mac: newDB(t), srv: newServerEnv(t), now: time.Date(2026, 12, 19, 10, 0, 0, 0, time.Local)}
	f.srv.srv.Ingest = func(tx *sql.Tx, device string, it BatchItem) error {
		return StoreBatchItem(tx, testWork, device, it, f.srv.now)
	}
	f.client = newClient(t, f.mac, f.srv.ts.URL, f.srv.token)
	gamma := addProject(t, f.mac, "gamma", "private")
	secret := addProject(t, f.mac, "secretshop", "work")
	open := addProject(t, f.mac, "openshop", "work")
	moved := addProject(t, f.mac, "moved", "private")
	if err := SetUpload(f.mac, testCfg, open, true); err != nil {
		t.Fatal(err)
	}
	homeOnServer(t, f.mac, moved, "baton/moved")
	f.gamma, f.secret, f.open, f.moved = gamma.ID, secret.ID, open.ID, moved.ID
	f.d1 = time.Date(2026, 12, 17, 12, 0, 0, 0, time.Local)
	f.d2 = time.Date(2026, 12, 18, 12, 0, 0, 0, time.Local)
	f.old = time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local) // before the live export's 7-day window
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.mac.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range []struct {
		key, project string
		ts           time.Time
	}{
		{"k1", f.gamma, f.d1}, {"k2", f.secret, f.d1}, {"k3", f.secret, f.d2}, {"k4", f.open, f.d2},
		{"k5", "", f.d2}, {"k6", "gone-project", f.d2}, {"k7", f.gamma, f.now},
	} {
		exec(`INSERT INTO usage (tool, session, msg_key, project_id, model, ts, input, output) VALUES ('claude', 's1', ?, ?, 'claude-sonnet-4', ?, 1000, 100)`,
			u.key, u.project, u.ts.Unix())
	}
	// brain_events.ts is in milliseconds.
	exec(`INSERT INTO brain_events (ts, tool, session, project_id, op, target) VALUES (?, 'claude', 's1', ?, 'read', '02_Projects/Gamma.md')`, f.d1.UnixMilli(), f.gamma)
	exec(`INSERT INTO brain_events (ts, tool, session, project_id, op, target) VALUES (?, 'claude', 's1', ?, 'read', '02_Projects/Secret.md')`, f.d1.UnixMilli(), f.secret)
	exec(`INSERT INTO brain_events (ts, tool, session, project_id, op, target) VALUES (?, 'codex', 's2', '', 'search', 'all')`, f.d2.UnixMilli())
	exec(`INSERT INTO brain_events (ts, tool, session, project_id, op, target, origin) VALUES (?, 'baton', '', '', 'write', 'x.md', 'baton')`, f.d2.UnixMilli())
	f.legacyBrainEvent = BrainEventPayload{TS: f.d1.UnixMilli(), Tool: "claude", Session: "s1", ProjectID: f.gamma, Op: "read", Target: "02_Projects/Gamma.md"}
	for _, r := range []struct {
		id, project, state, reason, gates string
		started                           time.Time
		usd                               float64
	}{
		{"r1", f.gamma, "merged", "", "ok   go test ./internal/secret_code.go", f.old, 1.5},
		{"r2", f.gamma, "running", "", "", f.now, 0},
		{"r3", f.secret, "failed", "gates failed", "FAIL secret", f.d2, 2},
		{"r4", f.open, "discarded", "", "ok", f.old.Add(time.Hour), 0.5}, // (one in review goes with the live export, see liveRun)
		{"r5", f.moved, "merged", "", "ok", f.old, 1},
		{"r6", f.gamma, "merged", "", "ok", f.d2, 1}, // ended within 7 days: the live export sends it
	} {
		exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, ended, usd, reason, summary, gates)
			VALUES (?, ?, 'T-1', 'claude', 'sonnet', 's', ?, 'main', '/tmp/wt', ?, ?, ?, ?, ?, 'did the thing', ?)`,
			r.id, r.project, "agent/"+r.id, r.state, r.started.Unix(), r.started.Add(time.Hour).Unix(), r.usd, r.reason, r.gates)
	}
	return f
}

func (f *backfillFixture) backfill(sink BulkSink) *Backfill {
	return &Backfill{Cfg: testCfg, DB: f.mac, Sink: sink, Now: func() time.Time { return f.now }, Chunk: 3,
		Prices: func() (usage.Prices, error) { return usage.SeedPrices(), nil }}
}

func TestBackfillDryRunCounts(t *testing.T) {
	f := newBackfillFixture(t)
	rep, err := f.backfill(nil).Run()
	if err != nil {
		t.Fatal(err)
	}
	want := []BackfillLine{
		{TableUsage, ClassNoProject, 1, 1}, {TableUsage, ClassPrivate, 2, 2}, {TableUsage, ClassUnknown, 1, 0},
		{TableUsage, ClassWorkTotals, 2, 0}, {TableUsage, ClassWorkUpload, 1, 1},
		{TableBrain, ClassNoProject, 1, 1}, {TableBrain, ClassPrivate, 1, 1}, {TableBrain, ClassWorkTotals, 1, 0},
		{TableRuns, ClassLiveExport, 2, 0}, {TableRuns, ClassPrivate, 1, 1}, {TableRuns, ClassServerHomed, 1, 0},
		{TableRuns, ClassWorkTotals, 1, 0}, {TableRuns, ClassWorkUpload, 1, 1},
		{TableTotals, ClassWorkTotals, 2, 2},
	}
	if !reflect.DeepEqual(rep.Lines, want) {
		t.Fatalf("lines:\n got %+v\nwant %+v", rep.Lines, want)
	}
	if n, _ := (&Outbox{DB: f.mac}).Len(); n != 0 || rep.Queued != 0 {
		t.Fatalf("dry run queued %d (outbox %d)", rep.Queued, n)
	}
	// Since cuts the history.
	b := f.backfill(nil)
	b.Since = time.Date(2026, 12, 18, 0, 0, 0, 0, time.Local)
	rep, err = b.Run()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range rep.Lines {
		if l.Table == TableUsage && l.Class == ClassPrivate && l.Rows != 1 {
			t.Fatalf("since: private usage rows = %d, want 1 (today's)", l.Rows)
		}
		if l.Table == TableTotals && l.Rows != 1 {
			t.Fatalf("since: totals = %d, want 1 (2026-12-18)", l.Rows)
		}
		if l.Table == TableBrain && l.Class != ClassNoProject {
			t.Fatalf("since: brain events of %s still counted (the 2026-12-17 ones): %+v", l.Class, l)
		}
	}
}

// serverCounts is what the server holds from the device.
type serverCounts struct {
	usage, brain, seen, runs int
	totals                   []string
}

func (f *backfillFixture) counts(t *testing.T) serverCounts {
	t.Helper()
	db := f.srv.db
	var c serverCounts
	for q, dst := range map[string]*int{
		`SELECT COUNT(*) FROM usage`:                        &c.usage,
		`SELECT COUNT(*) FROM brain_events`:                 &c.brain,
		`SELECT COUNT(*) FROM sat_brain_seen`:               &c.seen,
		`SELECT COUNT(*) FROM sat_state WHERE kind = 'run'`: &c.runs,
	} {
		if err := db.QueryRow(q).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := db.Query(`SELECT key FROM sat_state WHERE kind = 'totals' AND json_extract(payload, '$.day') < '2026-12-19' ORDER BY key`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		c.totals = append(c.totals, k)
	}
	return c
}

// TestBackfillThroughServerIsIdempotent: a backfill pushed through the real
// batch endpoint stores each row once, also against the one brain event an
// older Mac already sent without its id; a second backfill changes nothing.
// A work project with uploads off leaves only pseudonymous day totals.
func TestBackfillThroughServerIsIdempotent(t *testing.T) {
	f := newBackfillFixture(t)
	ctx := context.Background()
	// The regular export of an older Mac sent the gamma brain event without an id.
	tx, err := f.srv.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	legacy, _ := json.Marshal(f.legacyBrainEvent)
	if err := StoreBatchItem(tx, testWork, f.srv.device, BatchItem{Kind: KindBrainEvent, Payload: legacy}, f.srv.now); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	features, err := f.client.ServerFeatures(ctx)
	if err != nil || !HasFeature(features, FeatureBackfill) {
		t.Fatalf("features = %v, %v", features, err)
	}
	var first serverCounts
	for round := 1; round <= 2; round++ {
		rep, err := f.backfill(f.client.Outbox).Run()
		if err != nil {
			t.Fatal(err)
		}
		// usage: private 2, work with uploads on 1, no project 1; brain 2; runs 2; totals 2.
		if rep.Queued != 10 {
			t.Fatalf("round %d queued %d, want 10", round, rep.Queued)
		}
		if err := f.client.Push(ctx); err != nil {
			t.Fatal(err)
		}
		c := f.counts(t)
		if round == 1 {
			first = c
			ps, err := Pseudonym(f.mac, "work", f.secret)
			if err != nil {
				t.Fatal(err)
			}
			want := serverCounts{usage: 4, brain: 2, seen: 2, runs: 2, totals: []string{ps + "/2026-12-17", ps + "/2026-12-18"}}
			if !reflect.DeepEqual(c, want) {
				t.Fatalf("after the first backfill: %+v, want %+v", c, want)
			}
			continue
		}
		if !reflect.DeepEqual(c, first) {
			t.Fatalf("second backfill changed the server: %+v, first %+v", c, first)
		}
	}

	// Nothing of the uploads-off project reaches the server but its totals
	// under the pseudonym; no gate output, worktree or session either.
	dump := serverDump(t, f.srv.db)
	for _, bad := range []string{"secretshop", f.secret, "Secret.md", "secret_code", "/tmp/wt", "FAIL secret"} {
		if strings.Contains(dump, bad) {
			t.Fatalf("server holds %q:\n%s", bad, dump)
		}
	}
	var run RunPayload
	var raw string
	if err := f.srv.db.QueryRow(`SELECT payload FROM sat_state WHERE kind = 'run' AND key = 'r1'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(raw), &run); err != nil {
		t.Fatal(err)
	}
	if run.Project != "gamma" || run.Size != "s" || run.Branch != "agent/r1" || run.Gates != "passed" || run.State != "merged" ||
		run.USD != 1.5 || run.Ended != f.old.Add(time.Hour).Unix() {
		t.Fatalf("run r1 on the server: %+v", run)
	}
	var tot TotalsPayload
	ps, _ := Pseudonym(f.mac, "work", f.secret)
	if err := f.srv.db.QueryRow(`SELECT payload FROM sat_state WHERE kind = 'totals' AND key = ?`, ps+"/2026-12-18").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(raw), &tot); err != nil {
		t.Fatal(err)
	}
	if tot.Project != ps || tot.Runs != 1 || tot.RunUSD != 2 || tot.USD <= 0 {
		t.Fatalf("totals of 2026-12-18: %+v", tot)
	}

	// The server's read side shows them once the Mac's exporter has sent the
	// project rows (a run without its project row is not shown).
	x := &Exporter{DB: f.mac, Cfg: f.client.Cfg, Sink: f.client.Outbox, Now: f.client.Now, Prices: f.client.Prices}
	if err := x.Export(); err != nil {
		t.Fatal(err)
	}
	if err := f.client.Push(context.Background()); err != nil {
		t.Fatal(err)
	}
	runs, err := MacRuns(f.srv.db, testCfg, f.old.Add(-time.Hour))
	shown := map[string]bool{}
	for _, r := range runs {
		shown[r.RunID] = r.Device == "mac"
	}
	if err != nil || !shown["r1"] || !shown["r4"] {
		t.Fatalf("MacRuns = %+v, %v", runs, err)
	}
	totals, err := MacTotals(f.srv.db, testCfg, f.d1)
	if err != nil || len(totals) < 2 || totals[len(totals)-1].Day != "2026-12-17" {
		t.Fatalf("MacTotals = %+v, %v", totals, err)
	}
}

// serverDump is every satellite-fed row of the server as text.
func serverDump(t *testing.T, db *state.DB) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT payload FROM sat_state`,
		`SELECT tool || session || msg_key || project_id FROM usage`,
		`SELECT session || project_id || target FROM brain_events`,
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			b.WriteString(s + "\n")
		}
		_ = rows.Close()
	}
	return b.String()
}

// TestBrainEventDedup: the server stores a brain event with an id once,
// claims one matching row an older satellite sent without id per id, and
// stores events without an id as before.
func TestBrainEventDedup(t *testing.T) {
	db := newDB(t)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.Local)
	epoch := "e1"
	store := func(b BrainEventPayload) {
		t.Helper()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		p, _ := json.Marshal(b)
		if err := StoreBatchItem(tx, testWork, "dev1", BatchItem{Kind: KindBrainEvent, Payload: p, Epoch: epoch}, now); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	count := func() int {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM brain_events`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	ev := BrainEventPayload{TS: 100, Tool: "claude", Session: "s", Op: "read", Target: "a.md"}
	// Two identical reads in the same second, sent by an older Mac.
	store(ev)
	store(ev)
	for _, tc := range []struct {
		name string
		id   int64
		want int
	}{
		{"first id claims a legacy row", 1, 2},
		{"second id claims the other", 2, 2},
		{"replay of id 1", 1, 2},
		{"third id finds none left: new row", 3, 3},
		{"replay of id 3", 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := ev
			e.ID = tc.id
			store(e)
			if n := count(); n != tc.want {
				t.Fatalf("brain events = %d, want %d", n, tc.want)
			}
		})
	}
	store(ev) // no id: stored as before
	if n := count(); n != 4 {
		t.Fatalf("event without id: %d rows, want 4", n)
	}
	// A reset Mac database numbers its events from 1 again, under a new epoch.
	epoch = "e2"
	reset := BrainEventPayload{ID: 1, TS: 200, Tool: "claude", Session: "s9", Op: "write", Target: "b.md"}
	store(reset)
	store(reset)
	if n := count(); n != 5 {
		t.Fatalf("id 1 of a new epoch: %d rows, want 5", n)
	}
}

// TestServerFeaturesOldServer: a server that announces no features is not
// a backfill target.
func TestServerFeaturesOldServer(t *testing.T) {
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"v": Version, "applied": 0, "spend": Spend{}})
	}))
	t.Cleanup(old.Close)
	_, token, err := (&Server{DB: newDB(t)}).PairDevice("mac")
	if err != nil {
		t.Fatal(err)
	}
	c := newClient(t, newDB(t), old.URL, token)
	features, err := c.ServerFeatures(context.Background())
	if err != nil || HasFeature(features, FeatureBackfill) {
		t.Fatalf("old server: features %v, %v", features, err)
	}
}

// TestTotalsKeepCounts: past-day totals without item counts (a backfill)
// keep the counts the live push stored for that day.
func TestTotalsKeepCounts(t *testing.T) {
	db := newDB(t)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.Local)
	store := func(tp TotalsPayload) TotalsPayload {
		t.Helper()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		p, _ := json.Marshal(tp)
		if err := StoreBatchItem(tx, testWork, "dev1", BatchItem{Kind: KindTotals, Payload: p}, now); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		var raw string
		if err := db.QueryRow(`SELECT payload FROM sat_state WHERE kind = 'totals' AND key = ?`, tp.ProjectID+"/"+tp.Day).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var got TotalsPayload
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	live := TotalsPayload{ProjectID: "work-1", Project: "work-1", Day: "2026-12-18", USD: 1, Counts: map[string]int{"Ready": 3}}
	store(live)
	got := store(TotalsPayload{ProjectID: "work-1", Project: "work-1", Day: "2026-12-18", USD: 2, Counts: map[string]int{}, Runs: 1, RunUSD: 0.5})
	if got.USD != 2 || got.Runs != 1 || got.Counts["Ready"] != 3 {
		t.Fatalf("after the backfill: %+v", got)
	}
	got = store(TotalsPayload{ProjectID: "work-1", Project: "work-1", Day: "2026-12-18", USD: 3, Counts: map[string]int{"Done": 1}})
	if got.Counts["Ready"] != 0 || got.Counts["Done"] != 1 {
		t.Fatalf("new counts must replace: %+v", got)
	}
	got = store(TotalsPayload{ProjectID: "work-2", Project: "work-2", Day: "2026-12-17", Counts: map[string]int{}})
	if len(got.Counts) != 0 {
		t.Fatalf("first totals without counts: %+v", got)
	}
}

func TestEnqueueAllIsAtomic(t *testing.T) {
	o := &Outbox{DB: newDB(t)}
	err := o.EnqueueAll([]Queued{{KindUsage, UsagePayload{Tool: "claude", MsgKey: "a"}}, {"bogus", 1}})
	if err == nil {
		t.Fatal("unknown kind accepted")
	}
	if n, _ := o.Len(); n != 0 {
		t.Fatalf("a failed chunk left %d items", n)
	}
	if err := o.EnqueueAll([]Queued{{KindUsage, UsagePayload{Tool: "claude", MsgKey: "a"}}, {KindBrainEvent, BrainEventPayload{Op: "read"}}}); err != nil {
		t.Fatal(err)
	}
	if n, _ := o.Len(); n != 2 {
		t.Fatalf("outbox = %d, want 2", n)
	}
}
