package retention

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/state"
)

func openDB(t *testing.T) (*state.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.sqlite")
	db, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, path
}

func count(t *testing.T, db *state.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPrune(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	day := func(d int) int64 { return now.AddDate(0, 0, -d).Unix() }
	tests := []struct {
		name       string
		days       int
		wantEvents int
		wantBrain  int
	}{
		{"90 days keeps the recent two of each", 90, 2, 2},
		{"7 days keeps one", 7, 1, 1},
		{"0 keeps everything", 0, 4, 4},
		{"negative keeps everything", -5, 4, 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := openDB(t)
			for _, ts := range []int64{day(200), day(91), day(30), day(1)} {
				if _, err := db.Exec(`INSERT INTO events (ts, kind, text) VALUES (?, 'k', 't')`, ts); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec(`INSERT INTO brain_events (ts, op) VALUES (?, 'read')`, ts); err != nil {
					t.Fatal(err)
				}
			}
			res, err := Prune(db, now, tc.days)
			if err != nil {
				t.Fatal(err)
			}
			if got := count(t, db, "events"); got != tc.wantEvents {
				t.Errorf("events left = %d, want %d", got, tc.wantEvents)
			}
			if got := count(t, db, "brain_events"); got != tc.wantBrain {
				t.Errorf("brain_events left = %d, want %d", got, tc.wantBrain)
			}
			if res.Vacuumed {
				t.Error("a few rows free far less than a fifth of the pages: no VACUUM")
			}
			if tc.days > 0 && res.Deleted["events"] != int64(4-tc.wantEvents) {
				t.Errorf("deleted = %v", res.Deleted)
			}
		})
	}
}

// The file really shrinks, and rows that are not history are untouched.
func TestPruneShrinksFile(t *testing.T) {
	db, path := openDB(t)
	now := time.Now()
	old := now.AddDate(0, 0, -400).Unix()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for range 5000 {
		if _, err := tx.Exec(`INSERT INTO events (ts, kind, text) VALUES (?, 'k', ?)`, old, string(make([]byte, 500))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	before := size(t, path)
	if _, err := db.Exec(`INSERT INTO settings (key, value) VALUES ('keep', 'me')`); err != nil {
		t.Fatal(err)
	}
	settingsBefore := count(t, db, "settings") // 'keep' plus the new-install row Open leaves
	res, err := Prune(db, now, 90)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Vacuumed {
		t.Fatal("most pages are free: the file must be compacted")
	}
	if after := size(t, path); after >= before/2 {
		t.Fatalf("file did not shrink: %d -> %d", before, after)
	}
	if count(t, db, "settings") != settingsBefore {
		t.Fatal("settings must be untouched")
	}
}

func size(t *testing.T, p string) int64 {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// Deleting every old row must keep the newest one: without AUTOINCREMENT an emptied
// table numbers from 1 again, and the id cursors of baton serve would wait for ids
// that were already used.
func TestPruneKeepsNewestRowSoIDsKeepGrowing(t *testing.T) {
	db, _ := openDB(t)
	now := time.Now()
	old := now.AddDate(0, 0, -400).Unix()
	var lastID int64
	for i := 0; i < 3; i++ {
		r, err := db.Exec(`INSERT INTO events (ts, kind, text) VALUES (?, 'k', 't')`, old)
		if err != nil {
			t.Fatal(err)
		}
		lastID, _ = r.LastInsertId()
		if _, err := db.Exec(`INSERT INTO brain_events (ts, op) VALUES (?, 'read')`, old); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Prune(db, now, 90); err != nil {
		t.Fatal(err)
	}
	for _, tb := range []string{"events", "brain_events"} {
		if n := count(t, db, tb); n != 1 {
			t.Fatalf("%s left = %d, want only the newest", tb, n)
		}
	}
	r, err := db.Exec(`INSERT INTO events (ts, kind, text) VALUES (?, 'k', 't')`, now.Unix())
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := r.LastInsertId(); id <= lastID {
		t.Fatalf("new event id %d is not above the old maximum %d", id, lastID)
	}
}

// Old routine firings go, the newest firing of each routine and running ones stay.
func TestPruneRoutineRuns(t *testing.T) {
	db, _ := openDB(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	for _, id := range []int{1, 2} {
		if _, err := db.Exec(`INSERT INTO routines (id, name, kind, schedule, created, updated) VALUES (?, 'r', 'report', '{}', 1, 1)`, id); err != nil {
			t.Fatal(err)
		}
	}
	old := now.AddDate(0, 0, -200).Unix()
	recent := now.AddDate(0, 0, -1).Unix()
	rows := []struct {
		routine int
		state   string
		started int64
	}{{1, "done", old}, {1, "done", old}, {1, "running", old}, {1, "done", recent}, {2, "done", old}, {2, "done", old}}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO routine_runs (routine_id, state, origin, started) VALUES (?, ?, 'schedule', ?)`, r.routine, r.state, r.started); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Prune(db, now, 90)
	if err != nil {
		t.Fatal(err)
	}
	// Left: routine 1's running and recent rows, routine 2's newest old row.
	if got := count(t, db, "routine_runs"); got != 3 || res.Deleted["routine_runs"] != 3 {
		t.Errorf("routine_runs left = %d, deleted %v", got, res.Deleted)
	}
	if _, err := Prune(db, now, 0); err != nil {
		t.Fatal(err)
	}
	if got := count(t, db, "routine_runs"); got != 3 {
		t.Errorf("days 0 must keep everything, left %d", got)
	}
}

type usageRow struct {
	tool, session, key, project, model string
	ts                                 int64
	in, out                            int64
	usd                                float64
	device                             string
}

func addUsage(t *testing.T, db *state.DB, r usageRow) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO usage (tool, session, msg_key, project_id, model, ts, input, output, cache_write5m, cache_write1h, cache_read, reported_usd, device)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, 2, 3, ?, ?)`, r.tool, r.session, r.key, r.project, r.model, r.ts, r.in, r.out, r.usd, r.device); err != nil {
		t.Fatal(err)
	}
}

func sums(t *testing.T, db *state.DB) (in, out, c5, c1, cr int64, usd float64) {
	t.Helper()
	if err := db.QueryRow(`SELECT COALESCE(sum(input),0), COALESCE(sum(output),0), COALESCE(sum(cache_write5m),0), COALESCE(sum(cache_write1h),0),
		COALESCE(sum(cache_read),0), COALESCE(sum(reported_usd),0) FROM usage`).Scan(&in, &out, &c5, &c1, &cr, &usd); err != nil {
		t.Fatal(err)
	}
	return
}

// Old usage rows become one row per day, session, model and priced flag; the sums are
// exact, recent rows and other groups are untouched, and a second run changes nothing.
func TestRollUpUsage(t *testing.T) {
	db, _ := openDB(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.Local)
	old := now.AddDate(0, 0, -40)
	at := func(base time.Time, h int) int64 { return base.Add(time.Duration(h) * time.Minute).Unix() }
	for i := range 5 { // one old session, one day, one model: 5 rows -> 1
		addUsage(t, db, usageRow{"claude", "s1", "m" + string(rune('a'+i)), "p1", "opus", at(old, i), 10, 5, 0, ""})
	}
	addUsage(t, db, usageRow{"claude", "s1", "mp", "p1", "opus", at(old, 9), 100, 50, 0.5, ""})   // priced: its own group (single row)
	addUsage(t, db, usageRow{"claude", "s1", "mq", "p1", "opus", at(old, 10), 100, 50, 0.25, ""}) // priced: folds with the one above
	addUsage(t, db, usageRow{"claude", "s2", "n1", "p1", "sonnet", at(old, 1), 7, 7, 0, ""})      // another session: a single row, stays
	addUsage(t, db, usageRow{"claude", "s1", "next", "p1", "opus", at(old.AddDate(0, 0, 1), 0), 1, 1, 0, ""})
	addUsage(t, db, usageRow{"claude", "s1", "d1", "p1", "opus", at(old, 2), 4, 4, 0, "mac"}) // another device: its own group
	for i := range 3 {                                                                        // recent: untouched
		addUsage(t, db, usageRow{"claude", "s3", "r" + string(rune('a'+i)), "p1", "opus", at(now.AddDate(0, 0, -2), i), 1, 1, 0, ""})
	}
	in0, out0, c50, c10, cr0, usd0 := sums(t, db)
	total := count(t, db, "usage")

	res, err := Run(db, now, Policy{UsageRollupDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	if res.RolledUp != 5 { // 4 of the 5 plain rows + 1 of the 2 priced rows
		t.Fatalf("rolled up %d rows, want 5", res.RolledUp)
	}
	if got := count(t, db, "usage"); int64(got) != int64(total)-res.RolledUp {
		t.Fatalf("%d rows left of %d, rolled %d", got, total, res.RolledUp)
	}
	in, out, c5, c1, cr, usd := sums(t, db)
	if in != in0 || out != out0 || c5 != c50 || c1 != c10 || cr != cr0 || usd != usd0 {
		t.Fatalf("sums changed: %d/%d/%d/%d/%d/%v -> %d/%d/%d/%d/%d/%v", in0, out0, c50, c10, cr0, usd0, in, out, c5, c1, cr, usd)
	}
	var rolled, recent int
	_ = db.QueryRow(`SELECT count(*) FROM usage WHERE msg_key LIKE 'rollup:%'`).Scan(&rolled)
	_ = db.QueryRow(`SELECT count(*) FROM usage WHERE session = 's3'`).Scan(&recent)
	if rolled != 2 || recent != 3 {
		t.Fatalf("rolled rows %d (want 2: the plain and the priced group), recent rows %d (want 3)", rolled, recent)
	}
	var key string
	var input int64
	if err := db.QueryRow(`SELECT msg_key, input FROM usage WHERE msg_key LIKE 'rollup:%' AND msg_key LIKE '%:0:%'`).Scan(&key, &input); err != nil || input != 50 {
		t.Fatalf("plain group: %q %d (%v), want 5 x 10", key, input, err)
	}
	// Idempotent, and late rows of a folded day fold into it.
	before := count(t, db, "usage")
	if res, err := Run(db, now, Policy{UsageRollupDays: 30}); err != nil || res.RolledUp != 0 || count(t, db, "usage") != before {
		t.Fatalf("second run: %+v %v", res, err)
	}
	addUsage(t, db, usageRow{"claude", "s1", "late", "p1", "opus", at(old, 30), 3, 3, 0, ""})
	if res, err := Run(db, now, Policy{UsageRollupDays: 30}); err != nil || res.RolledUp != 1 {
		t.Fatalf("late row: %+v %v", res, err)
	}
	if err := db.QueryRow(`SELECT input FROM usage WHERE msg_key LIKE 'rollup:%' AND msg_key LIKE '%:0:%' AND device = ''`).Scan(&input); err != nil || input != 53 {
		t.Fatalf("after the late row: %d (%v), want 53", input, err)
	}
	if res, err := Run(db, now, Policy{}); err != nil || res.RolledUp != 0 {
		t.Fatalf("policy off rolled up: %+v %v", res, err)
	}
}

// A satellite folds only what it has exported (rowid <= cursor): the folded row keeps its
// rowid, so the exporter, which reads rowids above the cursor, never sends it again.
func TestRollUpUsageRespectsTheExportCursor(t *testing.T) {
	db, _ := openDB(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.Local)
	old := now.AddDate(0, 0, -40).Unix()
	for i := range 6 {
		addUsage(t, db, usageRow{"claude", "s1", "m" + string(rune('a'+i)), "p", "opus", old + int64(i), 1, 1, 0, ""})
	}
	var cursor int64
	_ = db.QueryRow(`SELECT rowid FROM usage WHERE msg_key = 'md'`).Scan(&cursor) // rows a..d exported
	if res, err := Run(db, now, Policy{UsageRollupDays: 30, UsageRowidLimit: -1}); err != nil || res.RolledUp != 0 {
		t.Fatalf("export not started: %+v %v", res, err)
	}
	res, err := Run(db, now, Policy{UsageRollupDays: 30, UsageRowidLimit: cursor})
	if err != nil || res.RolledUp != 3 {
		t.Fatalf("rolled %d (%v), want 3 of the 4 exported rows", res.RolledUp, err)
	}
	var above, maxRow int64
	_ = db.QueryRow(`SELECT count(*) FROM usage WHERE rowid > ?`, cursor).Scan(&above)
	_ = db.QueryRow(`SELECT max(rowid) FROM usage WHERE msg_key LIKE 'rollup:%'`).Scan(&maxRow)
	if above != 2 || maxRow > cursor {
		t.Fatalf("rows above the cursor %d (want the 2 unexported), rolled row at rowid %d > cursor %d", above, maxRow, cursor)
	}
}

func TestPruneBigTables(t *testing.T) {
	db, _ := openDB(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	day := func(d int) time.Time { return now.AddDate(0, 0, -d) }
	for _, d := range []int{200, 100, 10, 1} {
		ts := day(d).Unix()
		_, _ = db.Exec(`INSERT INTO gate_runs (ts, project_id, mode, check_name, ok, blocking, skipped) VALUES (?, 'p', 'full', 'go', 1, 1, 0)`, ts)
		_, _ = db.Exec(`INSERT INTO sessions (tool, session, started, ended) VALUES ('claude', ?, ?, ?)`, "s"+string(rune('a'+d%26)), ts, ts)
		_, _ = db.Exec(`INSERT INTO agent_sessions (tool, session, state, state_since, last_seen) VALUES ('claude', ?, 'ended', ?, ?)`, "s"+string(rune('a'+d%26)), ts, day(d).UnixMilli())
		_, _ = db.Exec(`INSERT INTO sat_commands (id, device, project_key, kind, payload, created, acked, result) VALUES (?, 'd', 'k', 'merge', '{}', ?, ?, 'ok')`, "c"+string(rune('a'+d%26)), ts, ts)
	}
	_, _ = db.Exec(`INSERT INTO sat_commands (id, device, project_key, kind, payload, created) VALUES ('pending', 'd', 'k', 'merge', '{}', ?)`, day(200).Unix()) // never acked: stays
	for range 10 {
		_, _ = db.Exec(`INSERT INTO sat_outbox (kind, payload, created) VALUES ('usage', '{}', 1)`)
	}
	res, err := Run(db, now, Policy{GateRunDays: 90, SessionDays: 90, OutboxMax: 4})
	if err != nil {
		t.Fatal(err)
	}
	for table, want := range map[string]int{"gate_runs": 2, "sessions": 2, "agent_sessions": 2, "sat_commands": 3, "sat_outbox": 4} {
		if got := count(t, db, table); got != want {
			t.Errorf("%s: %d rows left, want %d (deleted %v)", table, got, want, res.Deleted)
		}
	}
	// The outbox keeps the newest rows.
	var minSeq int64
	_ = db.QueryRow(`SELECT min(seq) FROM sat_outbox`).Scan(&minSeq)
	if minSeq != 7 {
		t.Errorf("oldest outbox seq %d, want 7 (10 rows, newest 4 kept)", minSeq)
	}
	// Zero keeps everything.
	if _, err := Run(db, now, Policy{}); err != nil {
		t.Fatal(err)
	}
	if count(t, db, "gate_runs") != 2 {
		t.Error("a zero policy deleted rows")
	}
	// The newest gate run survives even when it is older than the window.
	if _, err := Run(db, now.AddDate(1, 0, 0), Policy{GateRunDays: 30}); err != nil {
		t.Fatal(err)
	}
	if got := count(t, db, "gate_runs"); got != 1 {
		t.Errorf("gate_runs left %d, want only the newest", got)
	}
}

// Every project keeps its latest gate run and its latest session however old, so the project
// view, the MCP gate status and "last activity" never go blank; the rest of the old rows go.
func TestPruneKeepsEachProjectsLatestGateRunAndSession(t *testing.T) {
	db, _ := openDB(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	ts := func(d int) int64 { return now.AddDate(0, 0, -d).Unix() }
	for _, p := range []string{"a", "b"} {
		for _, d := range []int{300, 250, 200} {
			for _, chk := range []string{"go", "lint"} { // one run = several rows with one ts
				if _, err := db.Exec(`INSERT INTO gate_runs (ts, project_id, mode, check_name, ok, blocking, skipped) VALUES (?, ?, 'full', ?, 1, 1, 0)`, ts(d), p, chk); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.Exec(`INSERT INTO sessions (tool, session, project_id, started, ended) VALUES ('claude', ?, ?, ?, ?)`, p+string(rune('a'+d%26)), p, ts(d), ts(d)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A session without a project has nothing to keep.
	if _, err := db.Exec(`INSERT INTO sessions (tool, session, project_id, started, ended) VALUES ('claude', 'loose', '', ?, ?)`, ts(300), ts(300)); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(db, now, Policy{GateRunDays: 90, SessionDays: 90}); err != nil {
		t.Fatal(err)
	}
	if got := count(t, db, "gate_runs"); got != 4 { // 2 projects x the 2 rows of their latest run
		t.Errorf("gate_runs left %d, want 4 (the latest run of each project)", got)
	}
	var oldest int64
	_ = db.QueryRow(`SELECT min(ts) FROM gate_runs`).Scan(&oldest)
	if oldest != ts(200) {
		t.Errorf("kept the gate run of ts %d, want the latest (%d)", oldest, ts(200))
	}
	if got := count(t, db, "sessions"); got != 2 {
		t.Errorf("sessions left %d, want 2 (the latest of each project, none for the loose one)", got)
	}
}

// Days are the budget's calendar days in the given zone, not the machine's or UTC's: two rows
// 40 minutes apart that straddle local midnight stay two days, and two hours apart in one
// local day fold even though UTC puts them on different dates.
func TestRollUpUsageGroupsByTheGivenZone(t *testing.T) {
	prague, err := time.LoadLocation("Europe/Prague")
	if err != nil {
		t.Skip("no tz database")
	}
	db, _ := openDB(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	// 2026-10-30 23:50 Prague (CET+1 after the 25th: UTC+1) = 22:50 UTC; 00:10 Prague on the 31st = 23:10 UTC.
	a := time.Date(2026, 10, 30, 23, 50, 0, 0, prague).Unix()
	b := time.Date(2026, 10, 31, 0, 10, 0, 0, prague).Unix() // next local day, same UTC day as a
	// Two rows on 2026-11-02 local, at 00:30 and 23:30 Prague: UTC dates 11-01 and 11-02.
	c := time.Date(2026, 11, 2, 0, 30, 0, 0, prague).Unix()
	d := time.Date(2026, 11, 2, 23, 30, 0, 0, prague).Unix()
	for i, ts := range []int64{a, b, c, d} {
		addUsage(t, db, usageRow{"claude", "s1", "k" + string(rune('a'+i)), "p1", "opus", ts, 1, 1, 0, ""})
	}
	res, err := Run(db, now, Policy{UsageRollupDays: 30, Location: prague})
	if err != nil {
		t.Fatal(err)
	}
	if res.RolledUp != 1 || count(t, db, "usage") != 3 {
		t.Fatalf("rolled %d, %d rows left; want only c and d folded (one local day), a and b kept apart", res.RolledUp, count(t, db, "usage"))
	}
	var key string
	_ = db.QueryRow(`SELECT msg_key FROM usage WHERE msg_key LIKE 'rollup:%'`).Scan(&key)
	if !strings.HasPrefix(key, "rollup:2026-11-02:") {
		t.Errorf("the folded row's key %q should carry the local day 2026-11-02", key)
	}
}

// baton serve is another process on the same file: it commits between the roll-up's scan and its
// writes (a newer row, and a late row for an old day). The fold must still succeed (no
// SQLITE_BUSY_SNAPSHOT) and keep every sum exact; it reads its rows under the write lock, so the
// late row is folded too.
func TestRollUpUsageSurvivesAConcurrentWriter(t *testing.T) {
	db, path := openDB(t)
	serve, err := state.Open(path) // the server's own connection
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = serve.Close() }()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	old := now.AddDate(0, 0, -40)
	for i := range 6 {
		addUsage(t, db, usageRow{"claude", "s1", "m" + string(rune('a'+i)), "p1", "opus", old.Add(time.Duration(i) * time.Minute).Unix(), 10, 5, 0, ""})
	}
	afterRollupScan = func() {
		defer func() { afterRollupScan = nil }()
		addUsage(t, serve, usageRow{"claude", "s1", "new", "p1", "opus", now.Unix(), 1, 1, 0, ""})
		addUsage(t, serve, usageRow{"claude", "s1", "late", "p1", "opus", old.Add(time.Hour).Unix(), 7, 7, 0, ""})
	}
	t.Cleanup(func() { afterRollupScan = nil })
	in0 := int64(6*10 + 1 + 7)
	res, err := Run(db, now, Policy{UsageRollupDays: 30, Location: time.UTC})
	if err != nil {
		t.Fatalf("the roll-up failed against a concurrent writer: %v", err)
	}
	if res.RolledUp != 6 { // the 5 old ones and the late one, which the fold reads under the write lock
		t.Errorf("rolled up %d rows, want 6", res.RolledUp)
	}
	if in, _, _, _, _, _ := sums(t, db); in != in0 {
		t.Errorf("input sum %d, want %d", in, in0)
	}
	if got := count(t, db, "usage"); got != 2 { // the roll-up row and the new row
		t.Errorf("%d rows left, want 2", got)
	}
	// A second run changes nothing.
	if res, err = Run(db, now, Policy{UsageRollupDays: 30, Location: time.UTC}); err != nil || res.RolledUp != 0 {
		t.Fatalf("second run: %d rows, %v", res.RolledUp, err)
	}
}

// A chunk that meets a busy database is tried again; the lock is a write lock from the start of
// each chunk, so another connection holding the write lock for a moment only delays it.
func TestRollUpUsageWaitsForABusyWriter(t *testing.T) {
	db, path := openDB(t)
	serve, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = serve.Close() }()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	old := now.AddDate(0, 0, -40)
	for i := range 4 {
		addUsage(t, db, usageRow{"claude", "s1", "m" + string(rune('a'+i)), "p1", "opus", old.Add(time.Duration(i) * time.Minute).Unix(), 10, 5, 0, ""})
	}
	afterRollupScan = func() {
		defer func() { afterRollupScan = nil }()
		tx, err := serve.Begin()
		if err != nil {
			t.Error(err)
			return
		}
		if _, err := tx.Exec(`INSERT INTO events (ts, kind, project_id, text) VALUES (1, 'x', '', 'y')`); err != nil {
			t.Error(err)
		}
		go func() { time.Sleep(300 * time.Millisecond); _ = tx.Commit() }()
	}
	t.Cleanup(func() { afterRollupScan = nil })
	res, err := Run(db, now, Policy{UsageRollupDays: 30, Location: time.UTC})
	if err != nil || res.RolledUp != 3 {
		t.Fatalf("rolled %d, %v; want 3 after waiting for the writer", res.RolledUp, err)
	}
}

// T-58: a group that is already one folded row per day is not listed (and folded) again.
func TestRollUpCandidatesSkipFoldedGroups(t *testing.T) {
	db, _ := openDB(t)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	for i, days := range []int{40, 40, 41, 41} {
		addUsage(t, db, usageRow{"claude", "s1", "k" + string(rune('a'+i)), "p1", "opus", now.AddDate(0, 0, -days).Unix() + int64(i), 1, 1, 0, ""})
	}
	if _, err := Run(db, now, Policy{UsageRollupDays: 30, Location: time.UTC}); err != nil {
		t.Fatal(err)
	}
	cutoff := now.AddDate(0, 0, -30).Unix()
	cands, err := rollupCandidates(db, cutoff, 1<<62, time.UTC)
	if err != nil || len(cands) != 0 {
		t.Fatalf("candidates after the fold = %+v, %v; want none", cands, err)
	}
	// A late row brings its group back.
	addUsage(t, db, usageRow{"claude", "s1", "late", "p1", "opus", now.AddDate(0, 0, -40).Unix() + 100, 1, 1, 0, ""})
	if cands, err = rollupCandidates(db, cutoff, 1<<62, time.UTC); err != nil || len(cands) == 0 {
		t.Fatalf("candidates with a late row = %+v, %v", cands, err)
	}
}
