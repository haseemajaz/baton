package satellite

import (
	"errors"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/projects"
	"baton/internal/state"
	"baton/internal/usage"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// pseudonymWithdraws returns the pseudonym withdraws a sink recorded and
// forgets everything it held.
func pseudonymWithdraws(sink *recSink) []string {
	var out []string
	for _, it := range sink.items {
		if it.Kind == KindWithdraw && strings.Contains(string(it.Payload), `"work-`) {
			out = append(out, string(it.Payload))
		}
	}
	sink.items = nil
	return out
}

// A work project's pseudonym is withdrawn once when its totals start going
// under the real id (uploads on) or it is untracked, not while uploads stay
// off, and again on the next transition. The payload names the pseudonym
// only.
func TestExporterWithdrawsPseudonym(t *testing.T) {
	steps := []struct {
		name string
		do   func(t *testing.T, db *state.DB, p projects.Project)
		want int
	}{
		{"uploads stay off", func(t *testing.T, db *state.DB, p projects.Project) {}, 0},
		{"uploads on", func(t *testing.T, db *state.DB, p projects.Project) { must(t, SetUpload(db, testCfg, p, true)) }, 1},
		{"uploads still on", func(t *testing.T, db *state.DB, p projects.Project) {}, 0},
		{"uploads off again", func(t *testing.T, db *state.DB, p projects.Project) { must(t, SetUpload(db, testCfg, p, false)) }, 0},
		{"uploads on again", func(t *testing.T, db *state.DB, p projects.Project) { must(t, SetUpload(db, testCfg, p, true)) }, 1},
		{"back off", func(t *testing.T, db *state.DB, p projects.Project) { must(t, SetUpload(db, testCfg, p, false)) }, 0},
		{"untracked", func(t *testing.T, db *state.DB, p projects.Project) {
			must(t, projects.SetTrack(db, p.ID, projects.TrackIgnored))
		}, 1},
		{"stays untracked", func(t *testing.T, db *state.DB, p projects.Project) {}, 0},
	}
	db := newDB(t)
	shop := addProject(t, db, "shop-backend", "work")
	other := addProject(t, db, "other-shop", "work")
	priv := addProject(t, db, "gamma", "private")
	addItem(t, db, priv, backlog.Item{Status: backlog.Ready, Title: "gamma item"})
	ps, err := Pseudonym(db, testWork, shop.ID)
	if err != nil || ps != "work-1" {
		t.Fatalf("pseudonym = %q, %v", ps, err)
	}
	if _, err := Pseudonym(db, testWork, other.ID); err != nil { // stays off throughout
		t.Fatal(err)
	}
	sink := &recSink{}
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.Local)
	newX := func() *Exporter {
		return &Exporter{DB: db, Sink: sink, Now: func() time.Time { return now }, Prices: func() (usage.Prices, error) { return usage.SeedPrices(), nil }}
	}
	x := newX()
	for _, s := range steps {
		s.do(t, db, shop)
		must(t, x.Export())
		got := pseudonymWithdraws(sink)
		if len(got) != s.want {
			t.Fatalf("%s: %d pseudonym withdraws %v, want %d", s.name, len(got), got, s.want)
		}
		for _, w := range got {
			if w != `{"withdraw":"work-1","reason":"no longer sent"}` {
				t.Errorf("%s: payload %s", s.name, w)
			}
			if strings.Contains(w, shop.ID) || strings.Contains(w, "shop") {
				t.Errorf("%s: payload links the pseudonym to the project: %s", s.name, w)
			}
		}
		x = newX() // a restart between steps: the record survives it
	}
}

// Without a record (an older build) a pseudonym that no longer applies is
// withdrawn at once; one that still applies is not.
func TestExporterWithdrawsPseudonymWithoutRecord(t *testing.T) {
	db := newDB(t)
	on := addProject(t, db, "shop-on", "work")
	off := addProject(t, db, "shop-off", "work")
	must(t, SetUpload(db, testCfg, on, true))
	for _, p := range []projects.Project{on, off} {
		if _, err := Pseudonym(db, testWork, p.ID); err != nil {
			t.Fatal(err)
		}
	}
	sink := &recSink{}
	x := &Exporter{DB: db, Sink: sink, Now: time.Now, Prices: func() (usage.Prices, error) { return usage.SeedPrices(), nil }}
	must(t, x.Export())
	got := pseudonymWithdraws(sink)
	if len(got) != 1 || got[0] != `{"withdraw":"work-1","reason":"no longer sent"}` {
		t.Fatalf("withdraws %v, want work-1 only", got)
	}
}

// The server deletes the pseudonym rows of the device that withdrew, never
// another device's work-<n>, and the project stops being listed.
func TestIngestWithdrawPseudonym(t *testing.T) {
	e := newServerEnv(t)
	other, _, err := e.srv.PairDevice("other mac")
	if err != nil {
		t.Fatal(err)
	}
	put := func(device string, it BatchItem) {
		t.Helper()
		tx, err := e.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := StoreBatchItem(tx, testWork, device, it, e.now); err != nil {
			t.Fatal(err)
		}
		must(t, tx.Commit())
	}
	totals := `{"project_id":"work-1","project":"work-1","day":"2026-12-18","usd":1.5,"counts":{"Ready":2}}`
	for _, d := range []string{e.device, other} {
		put(d, BatchItem{Kind: KindTotals, Payload: []byte(totals)})
		put(d, BatchItem{Kind: KindTotals, Payload: []byte(`{"project_id":"work-2","project":"work-2","day":"2026-12-18","usd":1}`)})
	}
	count := func(device, project string) int {
		t.Helper()
		var n int
		must(t, e.db.QueryRow(`SELECT COUNT(*) FROM sat_state WHERE device = ? AND json_extract(payload, '$.project_id') = ?`, device, project).Scan(&n))
		return n
	}
	for _, tc := range []struct {
		name, payload      string
		mine1, other1, two int // rows left: this device's work-1, the other's work-1, this device's work-2
	}{
		{"not a project id", `{"withdraw":"work-1/../x"}`, 1, 1, 1},
		{"not an id at all", `{"withdraw":"not a pseudonym!"}`, 1, 1, 1},
		{"no id", `{"withdraw":""}`, 1, 1, 1},
		{"pseudonym", `{"withdraw":"work-1","reason":"no longer sent"}`, 0, 1, 1},
		{"again", `{"withdraw":"work-1","reason":"no longer sent"}`, 0, 1, 1},
	} {
		put(e.device, BatchItem{Kind: KindWithdraw, Payload: []byte(tc.payload)})
		if got := [3]int{count(e.device, "work-1"), count(other, "work-1"), count(e.device, "work-2")}; got != [3]int{tc.mine1, tc.other1, tc.two} {
			t.Fatalf("%s: rows %v, want %v", tc.name, got, [3]int{tc.mine1, tc.other1, tc.two})
		}
	}
	// work-10 is not work-1; rows matched by key alone (no project_id)
	// go with the pseudonym, a longer number's key does not.
	put(e.device, BatchItem{Kind: KindTotals, Payload: []byte(`{"project_id":"work-10","project":"work-10","day":"2026-12-18","usd":1}`)})
	for _, k := range []string{"work-1", "work-1/2026-12-17", "work-10/2026-12-17"} {
		if _, err := e.db.Exec(`INSERT INTO sat_state (device, kind, key, payload, updated) VALUES (?, ?, ?, '{}', 1)`, e.device, KindTotals, k); err != nil {
			t.Fatal(err)
		}
	}
	put(e.device, BatchItem{Kind: KindWithdraw, Payload: []byte(`{"withdraw":"work-1"}`)})
	var keys []string
	rows, err := e.db.Query(`SELECT key FROM sat_state WHERE device = ? ORDER BY key`, e.device)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k string
		must(t, rows.Scan(&k))
		keys = append(keys, k)
	}
	must(t, errors.Join(rows.Err(), rows.Close()))
	if got := strings.Join(keys, ","); got != "work-10/2026-12-17,work-10/2026-12-18,work-2/2026-12-18" {
		t.Fatalf("keys left after withdrawing work-1: %s", got)
	}
	if count(other, "work-1") != 1 {
		t.Fatal("the other device lost work-1")
	}
	list, err := MacProjects(e.db, testCfg)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, p := range list {
		listed[p.Device+"/"+p.LocalID] = true
	}
	if listed[e.device+"/work-1"] || !listed[other+"/work-1"] || !listed[e.device+"/work-2"] {
		t.Fatalf("listed %v", listed)
	}
}

// End to end: a work project with uploads off shows on the server as a
// pseudonym; switching uploads on removes it, and nothing the Mac sent names
// the project in the withdraw.
func TestPseudonymGoneWhenUploadsTurnOn(t *testing.T) {
	s := newSyncEnv(t)
	shop := addProject(t, s.mac, "shop-backend", "work")
	addItem(t, s.mac, shop, backlog.Item{Status: backlog.Ready, Title: "Secret shop feature"})
	listedPseudonyms := func() (n int) {
		t.Helper()
		list, err := MacProjects(s.e.db, testCfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range list {
			if isPseudonym(testWork, p.LocalID) {
				n++
			}
		}
		return n
	}
	s.cycle(t)
	if listedPseudonyms() != 1 {
		t.Fatalf("pseudonyms listed with uploads off: %d, want 1", listedPseudonyms())
	}
	if got := s.serverText(t); strings.Contains(got, "Secret shop feature") {
		t.Fatalf("server holds the item while uploads are off:\n%s", got)
	}
	must(t, SetUpload(s.mac, testCfg, shop, true))
	s.cycle(t)
	if n := listedPseudonyms(); n != 0 {
		t.Fatalf("pseudonyms listed with uploads on: %d, want 0", n)
	}
	if got := s.rowsOf(t, shop.ID); got[KindProject] != 1 || got[KindTotals] != 1 {
		t.Fatalf("real project rows %v, want the project and its totals", got)
	}
	if got := s.serverText(t); !strings.Contains(got, "Secret shop feature") {
		t.Fatalf("server lacks the item with uploads on:\n%s", got)
	}
	// Off again: the pseudonym totals come back.
	must(t, SetUpload(s.mac, testCfg, shop, false))
	s.cycle(t)
	if listedPseudonyms() != 1 {
		t.Fatalf("pseudonym not back after uploads off: %d", listedPseudonyms())
	}
}

// failSink fails every Enqueue while fail is set.
type failSink struct {
	recSink
	fail bool
}

func (f *failSink) Enqueue(kind string, payload any) error {
	if f.fail {
		return errors.New("outbox full")
	}
	return f.recSink.Enqueue(kind, payload)
}

// A removed project and a project that stopped being work withdraw their
// pseudonym once, whatever the outbox does: a failed enqueue leaves the
// record alone, so the withdraw is tried again.
func TestExporterWithdrawsPseudonymOfRemovedOrChangedProject(t *testing.T) {
	for _, tc := range []struct {
		name  string
		leave func(t *testing.T, db *state.DB, p projects.Project)
	}{
		{"removed", func(t *testing.T, db *state.DB, p projects.Project) {
			if _, err := db.Exec(`DELETE FROM projects WHERE id = ?`, p.ID); err != nil {
				t.Fatal(err)
			}
		}},
		{"profile work to private", func(t *testing.T, db *state.DB, p projects.Project) {
			if _, err := db.Exec(`UPDATE projects SET profile = 'private' WHERE id = ?`, p.ID); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newDB(t)
			shop := addProject(t, db, "shop-backend", "work")
			if _, err := Pseudonym(db, testWork, shop.ID); err != nil {
				t.Fatal(err)
			}
			sink := &failSink{}
			x := &Exporter{DB: db, Sink: sink, Now: time.Now, Prices: func() (usage.Prices, error) { return usage.SeedPrices(), nil }}
			must(t, x.Export())
			if got := pseudonymWithdraws(&sink.recSink); len(got) != 0 {
				t.Fatalf("withdrawn while pseudonymous: %v", got)
			}
			tc.leave(t, db, shop)
			sink.fail = true
			if err := x.Export(); err == nil {
				t.Fatal("a failed enqueue was not reported")
			}
			sink.fail = false
			for i, want := range []int{1, 0, 0} { // retried once, then not again
				must(t, x.Export())
				if got := pseudonymWithdraws(&sink.recSink); len(got) != want {
					t.Fatalf("export %d after the failure: %v, want %d withdraws", i+1, got, want)
				}
			}
		})
	}
}

// serverText is every sat_state payload on the server, joined.
func (s *syncEnv) serverText(t *testing.T) string {
	t.Helper()
	rows, err := s.e.db.Query(`SELECT payload FROM sat_state`)
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for rows.Next() {
		var p string
		must(t, rows.Scan(&p))
		all = append(all, p)
	}
	must(t, errors.Join(rows.Err(), rows.Close()))
	return strings.Join(all, "\n")
}
