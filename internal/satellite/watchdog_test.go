package satellite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"baton/internal/usage"

	"baton/internal/settings"
	"baton/internal/state"
)

type wdWorld struct {
	t      *testing.T
	db     *state.DB
	now    time.Time
	paired bool
	sent   []string
	w      *Watchdog
	logs   bytes.Buffer
}

func newWD(t *testing.T) *wdWorld {
	t.Helper()
	db, err := state.Open(t.TempDir() + "/s.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	x := &wdWorld{t: t, db: db, now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC), paired: true}
	x.w = &Watchdog{DB: db, After: 10 * time.Minute, Every: time.Minute, Remind: time.Hour,
		Paired: func() bool { return x.paired }, Now: func() time.Time { return x.now },
		Alerts: []Alert{func(title, body string) error { x.sent = append(x.sent, title+": "+body); return nil }},
		Logger: slog.New(slog.NewTextHandler(&x.logs, nil))}
	return x
}

func (x *wdWorld) answered(at time.Time) {
	x.t.Helper()
	if err := settings.Set(x.db, keyLinkOK, strconv.FormatInt(at.Unix(), 10)); err != nil {
		x.t.Fatal(err)
	}
}

func (x *wdWorld) failed(detail string) {
	x.t.Helper()
	_ = settings.Set(x.db, keyLinkFailed, strconv.FormatInt(x.now.Unix(), 10))
	_ = settings.Set(x.db, keyLinkError, detail)
}

// tick advances the clock one minute at a time and checks, d in total.
func (x *wdWorld) tick(d time.Duration) {
	for range int(d / time.Minute) {
		x.now = x.now.Add(time.Minute)
		x.w.Check()
	}
}

func TestWatchdogAlertsOnceWhenTheServerIsSilentThenWhenItIsBack(t *testing.T) {
	x := newWD(t)
	x.answered(x.now)
	x.w.Check()
	x.tick(9 * time.Minute)
	if len(x.sent) != 0 {
		t.Fatalf("alerted at 9 minutes: %v", x.sent)
	}
	x.failed("network error or timeout")
	x.tick(3 * time.Minute) // 12 minutes of silence
	if len(x.sent) != 1 || !strings.Contains(x.sent[0], "Baton server silent") || !strings.Contains(x.sent[0], "network error or timeout") {
		t.Fatalf("alerts after 12 minutes: %v", x.sent)
	}
	x.tick(30 * time.Minute)
	if len(x.sent) != 1 {
		t.Fatalf("a second alert before the reminder: %v", x.sent)
	}
	x.tick(30 * time.Minute) // the reminder after an hour
	if len(x.sent) != 2 || !strings.Contains(x.sent[1], "still silent") {
		t.Fatalf("no reminder: %v", x.sent)
	}
	x.answered(x.now)
	x.tick(time.Minute)
	if len(x.sent) != 3 || !strings.Contains(x.sent[2], "answers again") {
		t.Fatalf("no recovery message: %v", x.sent)
	}
	for range 20 { // the server keeps answering
		x.answered(x.now.Add(time.Minute))
		x.tick(time.Minute)
	}
	if len(x.sent) != 3 {
		t.Fatalf("alerts after the recovery without silence: %v", x.sent)
	}
}

// A Mac that was asleep did not watch the server: the count restarts at the wake-up.
func TestWatchdogIgnoresTheMacSleeping(t *testing.T) {
	x := newWD(t)
	x.answered(x.now)
	x.w.Check()
	x.now = x.now.Add(5 * time.Hour) // lid closed
	x.w.Check()
	x.tick(9 * time.Minute)
	if len(x.sent) != 0 {
		t.Fatalf("alerted because the Mac slept: %v", x.sent)
	}
	x.tick(2 * time.Minute) // really silent for 11 minutes since the wake-up
	if len(x.sent) != 1 {
		t.Fatalf("no alert after real silence: %v", x.sent)
	}
}

func TestWatchdogCountsFromStartWhenTheServerNeverAnswered(t *testing.T) {
	x := newWD(t)
	x.w.Check()
	x.tick(9 * time.Minute)
	if len(x.sent) != 0 {
		t.Fatalf("early alert: %v", x.sent)
	}
	x.tick(2 * time.Minute)
	if len(x.sent) != 1 {
		t.Fatalf("a server that never answered must alert: %v", x.sent)
	}
}

func TestWatchdogNeedsAPairedMacAndASwitchOn(t *testing.T) {
	x := newWD(t)
	x.paired = false
	x.w.Check()
	x.tick(30 * time.Minute)
	if len(x.sent) != 0 {
		t.Fatalf("an unpaired Mac has no server to watch: %v", x.sent)
	}
	x.w.After = 0
	x.paired = true
	ctx, cancel := t.Context(), func() {}
	defer cancel()
	x.w.Run(ctx) // After = 0: returns at once, watching nothing
}

// One channel failing does not stop the others, and the failure is logged without the message's secrets.
func TestWatchdogTriesEveryChannel(t *testing.T) {
	x := newWD(t)
	var got []string
	x.w.Alerts = []Alert{
		func(string, string) error { return errors.New("osascript missing") },
		func(title, _ string) error { got = append(got, title); return nil },
	}
	x.w.Check()
	x.tick(11 * time.Minute)
	if len(got) != 1 {
		t.Fatalf("second channel got %v", got)
	}
	if !strings.Contains(x.logs.String(), "osascript missing") {
		t.Errorf("channel failure not logged: %s", x.logs.String())
	}
}

func TestOfflineLogSaysItOnceAndOnRecovery(t *testing.T) {
	var o offlineLog
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if msg, ok := o.failed(t0); !ok || !strings.Contains(msg, "unreachable") {
		t.Fatalf("first failure: %q %v", msg, ok)
	}
	for i := 1; i < 40; i++ { // every 15 s for 10 minutes less a tick: silent
		if _, ok := o.failed(t0.Add(time.Duration(i) * 15 * time.Second)); ok {
			t.Fatalf("logged again after %d ticks", i)
		}
	}
	if msg, ok := o.failed(t0.Add(10 * time.Minute)); !ok || !strings.Contains(msg, "still unreachable") {
		t.Fatalf("reminder: %q %v", msg, ok)
	}
	if d, was := o.recovered(t0.Add(12 * time.Minute)); !was || d != 12*time.Minute {
		t.Fatalf("recovered %v %v", d, was)
	}
	if _, was := o.recovered(t0.Add(13 * time.Minute)); was {
		t.Fatal("a second recovery message")
	}
	if _, ok := o.failed(t0.Add(14 * time.Minute)); !ok {
		t.Fatal("a new outage must be logged")
	}
}

// The outbox cap is enforced by the push loop itself: with the server away, the queue stays at
// the cap (oldest rows gone) without anyone running `baton prune`.
func TestPushCapsTheOutboxWhileOffline(t *testing.T) {
	e := newServerEnv(t) // only for a well-formed device token
	db := newDB(t)
	c := newClient(t, db, "http://127.0.0.1:1", e.token) // nothing listens: unreachable
	c.Cfg.Retention.OutboxMax = 5
	for range 12 {
		if err := c.Outbox.Enqueue(KindBrainEvent, map[string]any{"op": "read"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Push(context.Background()); !errors.Is(err, ErrUnreachable) && err == nil {
		t.Fatalf("push: %v", err)
	}
	var n, minSeq, notices int
	if err := db.QueryRow(`SELECT count(*), min(seq) FROM sat_outbox WHERE kind = ?`, KindBrainEvent).Scan(&n, &minSeq); err != nil {
		t.Fatal(err)
	}
	_ = db.QueryRow(`SELECT count(*) FROM sat_outbox WHERE kind = ?`, KindDropped).Scan(&notices)
	if n != 5 || minSeq != 8 || notices != 1 {
		t.Fatalf("%d brain events queued from seq %d and %d notices; want the newest 5 (from seq 8) and one notice of the drop", n, minSeq, notices)
	}
	c.Cfg.Retention.OutboxMax = 0 // no cap: nothing more is dropped
	for range 3 {
		_ = c.Outbox.Enqueue(KindBrainEvent, map[string]any{"op": "read"})
	}
	_ = c.Push(context.Background())
	_ = db.QueryRow(`SELECT count(*) FROM sat_outbox`).Scan(&n)
	if n < 9 { // 5 events, the notice and the 3 new ones
		t.Errorf("%d rows after the uncapped push, want 9", n)
	}
}

// The cap drops only usage, session and brain-event items, oldest first. A withdraw (a privacy
// promise) and the state snapshots stay however old, so the queue may remain above the cap. A
// drop is an event on the Mac and one small notice for the server (further drops add to it).
func TestOutboxCapKeepsWithdrawAndSnapshots(t *testing.T) {
	db := newDB(t)
	o := &Outbox{DB: db, Now: func() time.Time { return time.Unix(5000, 0) }}
	must := func(kind string, payload any) {
		t.Helper()
		if err := o.Enqueue(kind, payload); err != nil {
			t.Fatal(err)
		}
	}
	must(KindWithdraw, WithdrawPayload{Withdraw: "abcdef012345", Reason: "no longer sent"}) // the oldest row of all
	must(KindProject, map[string]any{"project_id": "abcdef012345", "name": "alpha"})
	must(KindItem, map[string]any{"project_id": "abcdef012345", "id": "T-1"})
	must(KindSpend, map[string]any{"day": "2026-12-01"})
	must(KindTotals, map[string]any{"project_id": "abcdef012345", "day": "2026-12-01"})
	for range 6 {
		must(KindUsage, map[string]any{"tool": "claude", "msg_key": "k"})
	}
	must(KindSession, map[string]any{"tool": "claude", "session": "s"})
	must(KindBrainEvent, map[string]any{"op": "read"})

	// 13 rows, cap 8: five of the oldest droppable go (usage first, being older).
	n, err := o.Cap(8)
	if err != nil || n != 5 {
		t.Fatalf("Cap = %d, %v; want 5 dropped", n, err)
	}
	kinds := map[string]int{}
	rows, err := db.Query(`SELECT kind, count(*) FROM sat_outbox GROUP BY kind`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k string
		var c int
		_ = rows.Scan(&k, &c)
		kinds[k] = c
	}
	_ = rows.Close()
	for _, k := range []string{KindWithdraw, KindProject, KindItem, KindSpend, KindTotals} {
		if kinds[k] != 1 {
			t.Errorf("%s: %d queued after the cap, want it kept", k, kinds[k])
		}
	}
	if kinds[KindUsage] != 1 || kinds[KindSession] != 1 || kinds[KindBrainEvent] != 1 || kinds[KindDropped] != 1 {
		t.Errorf("queue after the cap: %v", kinds)
	}
	var payload string
	_ = db.QueryRow(`SELECT payload FROM sat_outbox WHERE kind = ?`, KindDropped).Scan(&payload)
	var d DroppedPayload
	if err := json.Unmarshal([]byte(payload), &d); err != nil || d.Dropped != 5 || d.Usage != 5 {
		t.Errorf("dropped notice %q (%v)", payload, err)
	}
	var ev int
	_ = db.QueryRow(`SELECT count(*) FROM events WHERE kind = 'satellite' AND text LIKE '%dropped 5%'`).Scan(&ev)
	if ev != 1 {
		t.Errorf("%d events on the Mac about the drop, want 1", ev)
	}

	// Only protected items left over the cap: nothing more goes, and no second notice.
	for range 3 {
		must(KindItem, map[string]any{"project_id": "abcdef012345", "id": "T-2"})
	}
	if n, err := o.Cap(3); err != nil || n != 3 {
		t.Fatalf("second Cap = %d, %v (the remaining usage, session and brain event)", n, err)
	}
	if n, err := o.Cap(3); err != nil || n != 0 {
		t.Fatalf("third Cap = %d, %v; protected items are never dropped", n, err)
	}
	var withdraws, notices int
	_ = db.QueryRow(`SELECT count(*) FROM sat_outbox WHERE kind = ?`, KindWithdraw).Scan(&withdraws)
	_ = db.QueryRow(`SELECT count(*), max(json_extract(payload, '$.dropped')) FROM sat_outbox WHERE kind = ?`, KindDropped).Scan(&notices, &d.Dropped)
	if withdraws != 1 || notices != 1 || d.Dropped != 8 {
		t.Errorf("withdraws %d, notices %d, dropped in the notice %d; want 1, 1, 8", withdraws, notices, d.Dropped)
	}
}

// The server turns the notice into an alert in its health strip and an event; a garbled or empty
// one is skipped.
func TestServerStoresTheDroppedNotice(t *testing.T) {
	e := newServerEnv(t)
	tx, err := e.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(9000, 0)
	if err := StoreBatchItem(tx, testWork, "mac", BatchItem{Kind: KindDropped, Payload: []byte(`{"dropped":7,"usage":5,"session":2}`)}, now); err != nil {
		t.Fatal(err)
	}
	if err := StoreBatchItem(tx, testWork, "mac", BatchItem{Kind: KindDropped, Payload: []byte(`{"dropped":0}`)}, now); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var msg string
	if err := e.db.QueryRow(`SELECT message FROM ops_alerts WHERE name = ?`, "mac-dropped:mac").Scan(&msg); err != nil || !strings.Contains(msg, "dropped 7") {
		t.Fatalf("alert %q (%v)", msg, err)
	}
	var n int
	_ = e.db.QueryRow(`SELECT count(*) FROM events WHERE kind = 'satellite'`).Scan(&n)
	if n != 1 {
		t.Errorf("%d events, want 1", n)
	}
}

// A Mac's setup problems (names only) become an alert in the server's health strip until the Mac reports
// none; names that are not plain words are dropped, and the text never carries anything but the names.
func TestServerStoresTheMacSetupProblems(t *testing.T) {
	e := newServerEnv(t)
	store := func(payload string) {
		t.Helper()
		tx, err := e.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := StoreBatchItem(tx, testWork, "mac", BatchItem{Kind: KindSetup, Payload: []byte(payload)}, time.Unix(9000, 0)); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	store(`{"problems":["upgrade-roots","Not A Name/../etc","upgrade-vault"]}`)
	var msg string
	if err := e.db.QueryRow(`SELECT message FROM ops_alerts WHERE name = 'mac-setup:mac'`).Scan(&msg); err != nil ||
		!strings.Contains(msg, "2 setup problem(s) (upgrade-roots, upgrade-vault)") || strings.Contains(msg, "etc") {
		t.Fatalf("alert %q (%v)", msg, err)
	}
	// Well-formed but unknown names are dropped, repeats counted once, and a flood is bounded.
	flood := `{"problems":["upgrade-roots","upgrade-roots","something-else","upgrade-vault","upgrade-vault"`
	for i := 0; i < 50; i++ {
		flood += `,"upgrade-x` + strings.Repeat("a", i) + `"`
	}
	store(flood + `]}`)
	if err := e.db.QueryRow(`SELECT message FROM ops_alerts WHERE name = 'mac-setup:mac'`).Scan(&msg); err != nil ||
		!strings.Contains(msg, "2 setup problem(s) (upgrade-roots, upgrade-vault)") || strings.Contains(msg, "something") || strings.Contains(msg, "upgrade-x") {
		t.Fatalf("alert %q (%v)", msg, err)
	}
	store(`{"problems":[]}`)
	if n := count(t, e.db, `SELECT COUNT(*) FROM ops_alerts WHERE name = 'mac-setup:mac'`); n != 0 {
		t.Fatalf("alert not cleared (%d)", n)
	}
}

// The exporter tells the server about the setup problems once, and again when the list changes.
func TestExporterReportsSetupProblemsOnChange(t *testing.T) {
	db := newDB(t)
	sink := &recSink{}
	problems := []string{"upgrade-roots"}
	x := &Exporter{DB: db, Sink: sink, Now: time.Now, Setup: func() []string { return problems },
		Prices: func() (usage.Prices, error) { return usage.SeedPrices(), nil }}
	setups := func() int {
		n := 0
		for _, it := range sink.items {
			if it.Kind == KindSetup {
				n++
			}
		}
		sink.items = nil
		return n
	}
	for i, want := range []int{1, 0} {
		if err := x.Export(); err != nil {
			t.Fatal(err)
		}
		if got := setups(); got != want {
			t.Fatalf("export %d sent %d setup items, want %d", i, got, want)
		}
	}
	problems = nil
	if err := x.Export(); err != nil {
		t.Fatal(err)
	}
	if got := setups(); got != 1 {
		t.Fatalf("the cleared list was not sent (%d)", got)
	}
}

// T-58: a project has one pending totals row per day, replaced by a newer one; a row that is being
// pushed can be acked without taking the newer one with it.
func TestOutboxReplacesPendingTotals(t *testing.T) {
	db := newDB(t)
	o := &Outbox{DB: db}
	put := func(project, day string, usd float64) {
		t.Helper()
		if err := o.Enqueue(KindTotals, TotalsPayload{ProjectID: project, Day: day, USD: usd}); err != nil {
			t.Fatal(err)
		}
	}
	put("work-1", "2026-12-01", 1)
	inFlight, err := o.Pending(10)
	if err != nil || len(inFlight) != 1 {
		t.Fatalf("pending %v, %v", inFlight, err)
	}
	put("work-1", "2026-12-01", 2)
	put("work-2", "2026-12-01", 5)
	put("work-1", "2026-12-02", 3) // the next day keeps the last totals of the day before
	if n, err := o.Len(); err != nil || n != 3 {
		t.Fatalf("%d rows queued (%v), want one per project and day", n, err)
	}
	if err := o.Done(inFlight[0].Seq); err != nil {
		t.Fatal(err)
	}
	items, err := o.Pending(10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range items {
		var p TotalsPayload
		if err := json.Unmarshal(it.Payload, &p); err != nil || it.Seq <= inFlight[0].Seq {
			t.Fatalf("item %+v, %v", it, err)
		}
		got = append(got, fmt.Sprintf("%s %s %g", p.ProjectID, p.Day, p.USD))
	}
	if want := "work-1 2026-12-01 2, work-2 2026-12-01 5, work-1 2026-12-02 3"; strings.Join(got, ", ") != want {
		t.Errorf("queued %v, want %s", got, want)
	}
}

// T-58: a further drop queues the merged counts under a new seq: the server may have stored the old
// row already (a lost ack) and would discard an update of it as a duplicate.
func TestOutboxCapRequeuesTheDroppedNotice(t *testing.T) {
	db := newDB(t)
	o := &Outbox{DB: db}
	fill := func() {
		for range 3 {
			if err := o.Enqueue(KindBrainEvent, map[string]any{"op": "read"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	notice := func() (seq int64, d DroppedPayload) {
		var p string
		var n int
		if err := db.QueryRow(`SELECT count(*), max(seq), payload FROM sat_outbox WHERE kind = ?`, KindDropped).Scan(&n, &seq, &p); err != nil || n != 1 {
			t.Fatalf("%d notices, %v", n, err)
		}
		if err := json.Unmarshal([]byte(p), &d); err != nil {
			t.Fatal(err)
		}
		return seq, d
	}
	fill()
	if _, err := o.Cap(1); err != nil {
		t.Fatal(err)
	}
	first, _ := notice()
	fill()
	if _, err := o.Cap(1); err != nil {
		t.Fatal(err)
	}
	second, d := notice()
	if second <= first || d.Dropped != 6 || d.BrainEvent != 6 {
		t.Errorf("notice seq %d after %d with %+v, want a later seq and 6 dropped", second, first, d)
	}
}
