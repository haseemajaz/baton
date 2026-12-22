package satellite

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/planlimits"
	"baton/internal/settings"
	"baton/internal/spending"
	"baton/internal/usage"
)

// The server's effective limits and plan readings reach the Mac with every
// answer, and the Mac's dispatcher obeys them; the Mac's readings and month
// spend reach the server.
func TestSyncSharesLimitsReadingsAndMonth(t *testing.T) {
	e := newServerEnv(t)
	e.srv.Own = func(time.Time) (float64, int) { return 10, 0 }
	e.srv.Ingest = func(tx *sql.Tx, device string, it BatchItem) error {
		return StoreBatchItem(tx, testWork, device, it, e.now)
	}
	if err := spending.SetOverride(e.db, spending.Limits{DailyUSD: 12, CapUSD: map[string]float64{"s": 3, "m": 8, "l": 12},
		CodexRunsPerDay: 2, MonthlyUSD: 400}); err != nil {
		t.Fatal(err)
	}
	reset := e.now.Add(time.Hour).Unix()
	if err := planlimits.Record(e.db, planlimits.Reading{Tool: planlimits.ToolCodex, LimitID: "codex", Via: planlimits.ViaCodexLog,
		At: e.now.Unix(), Windows: []planlimits.Window{{Name: planlimits.WindowFiveHour, UsedPct: 95, WindowMin: 300, ResetsAt: reset}}}, e.now); err != nil {
		t.Fatal(err)
	}
	mac := newDB(t)
	c := newClient(t, mac, e.ts.URL, e.token)
	c.Now = func() time.Time { return e.now }
	// The Mac's own Claude reading and a run earlier this month.
	if err := planlimits.Record(mac, planlimits.Reading{Tool: planlimits.ToolClaude, Via: planlimits.ViaStatusLine, At: e.now.Unix(),
		Windows: []planlimits.Window{{Name: planlimits.WindowWeekly, UsedPct: 40, WindowMin: 10080, ResetsAt: reset}}}, e.now); err != nil {
		t.Fatal(err)
	}
	if _, err := mac.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, usd, cap_usd)
		VALUES ('r-1', 'p', 'T-1', 'claude', 'm', 's', 'b', 'main', '/x', 'merged', ?, 25, 3)`, e.now.AddDate(0, 0, -5).Unix()); err != nil {
		t.Fatal(err)
	}
	x := &Exporter{DB: mac, Cfg: c.Cfg, Sink: c.Outbox, Now: c.Now, Prices: c.Prices}
	if err := x.Export(); err != nil {
		t.Fatal(err)
	}
	if err := c.Push(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Mac side: the server's limits are in force, its Codex reading blocks Codex.
	cfg := config.Default()
	cfg.Role = config.RoleSatellite
	lim, src := spending.Effective(mac, cfg)
	if src != spending.SourceServer || lim.DailyUSD != 12 || lim.MonthlyUSD != 400 {
		t.Fatalf("Mac limits %+v from %s", lim, src)
	}
	if w, ok := planlimits.Blocked(mac, planlimits.ToolCodex, e.now); !ok || w.Source != planlimits.SourceServer {
		t.Fatalf("Mac codex wait = %+v, %v", w, ok)
	}
	p := addProject(t, mac, "gamma", "private")
	addItem(t, mac, p, backlog.Item{Status: backlog.Ready, Title: "work", Size: "s"})
	d := &dispatch.Dispatcher{DB: mac, Cfg: cfg, External: External(mac), ExternalMonth: ExternalMonth(mac), Now: c.Now,
		Prices: func() (usage.Prices, error) { return usage.SeedPrices(), nil }}
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err == nil || !strings.Contains(err.Error(), dispatch.ReasonBudget) {
		t.Fatalf("$10 server spend + $3 cap over the server's $12: %v", err)
	}

	// Server side: the Mac's reading under its device, its month spend.
	got, err := planlimits.List(e.db)
	if err != nil {
		t.Fatal(err)
	}
	var fromMac *planlimits.Reading
	for i := range got {
		if got[i].Source == e.device {
			fromMac = &got[i]
		}
	}
	if fromMac == nil || fromMac.Tool != planlimits.ToolClaude || fromMac.Windows[0].UsedPct != 40 {
		t.Fatalf("server readings = %+v", got)
	}
	if usd := ExternalMonth(e.db)(e.now.Format("2006-01"), e.now.Format("2006-01-02")); usd != 25 {
		t.Fatalf("server sees Mac month spend %v, want 25", usd)
	}
	if usd := ExternalMonth(e.db)("2026-01", "2026-01-01"); usd != 0 {
		t.Fatalf("other month counted: %v", usd)
	}
}

// A reading a device sends is stored under that device whatever its
// payload claims; an invalid one is skipped; usage rows carry the device.
func TestBatchPlanLimitAndUsageDevice(t *testing.T) {
	e := newServerEnv(t)
	forged, _ := json.Marshal(planlimits.Reading{Tool: planlimits.ToolClaude, Source: "", Via: "statusline", At: 5,
		Windows: []planlimits.Window{{Name: "five_hour", UsedPct: 50}}})
	bad, _ := json.Marshal(planlimits.Reading{Tool: "gemini", At: 5})
	// A reading from the future (a satellite trying to hold the VM's Codex runs back) is dropped.
	future, _ := json.Marshal(planlimits.Reading{Tool: planlimits.ToolCodex, LimitID: "codex", Via: "codex_log", At: e.now.Add(time.Hour).Unix(),
		Windows: []planlimits.Window{{Name: "weekly", UsedPct: 99, WindowMin: 10080, ResetsAt: e.now.AddDate(1, 0, 0).Unix()}}})
	use, _ := json.Marshal(UsagePayload{Tool: "claude", Session: "s", MsgKey: "m1", TS: 1, Input: 1})
	b := Batch{V: Version, Device: e.device, Epoch: "e1", Seq: 1, Items: []BatchItem{
		{Seq: 1, Kind: KindPlanLimit, Payload: forged}, {Seq: 2, Kind: KindPlanLimit, Payload: bad}, {Seq: 3, Kind: KindUsage, Payload: use},
		{Seq: 4, Kind: KindPlanLimit, Payload: future}}}
	e.srv.Ingest = func(tx *sql.Tx, device string, it BatchItem) error {
		return StoreBatchItem(tx, testWork, device, it, e.now)
	}
	code, body := e.do(t, http.MethodPost, "/api/sat/batch", b)
	if code != http.StatusOK {
		t.Fatalf("batch %d %s", code, body)
	}
	got, err := planlimits.List(e.db)
	if err != nil || len(got) != 1 || got[0].Source != e.device {
		t.Fatalf("readings = %+v, %v", got, err)
	}
	var dev string
	if err := e.db.QueryRow(`SELECT device FROM usage WHERE msg_key = ?`, e.device+":m1").Scan(&dev); err != nil || dev != e.device {
		t.Fatalf("usage device = %q, %v", dev, err)
	}
	var res BatchResponse
	if err := json.Unmarshal(body, &res); err != nil || res.Limits == nil || res.Limits.DailyUSD != 50 {
		t.Fatalf("batch response limits = %+v, %v", res.Limits, err)
	}
}

// The link status follows the last request: connected after an answer,
// unreachable after a network error.
func TestLinkStatus(t *testing.T) {
	e := newServerEnv(t)
	mac := newDB(t)
	if st := Link(mac); st.Connected || !st.LastOK.IsZero() {
		t.Fatalf("fresh link = %+v", st)
	}
	c := newClient(t, mac, e.ts.URL, e.token)
	now := e.now
	c.Now = func() time.Time { return now }
	if err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := Link(mac); !st.Connected || !st.LastOK.Equal(now) {
		t.Fatalf("after ping = %+v", st)
	}
	e.ts.Close()
	now = now.Add(time.Minute)
	if err := c.Ping(context.Background()); err == nil {
		t.Fatal("ping to a closed server succeeded")
	}
	if st := Link(mac); st.Connected || !st.LastFail.Equal(now) || st.Error == "" {
		t.Fatalf("after failure = %+v", st)
	}
}

// A dispatch command pauses and resumes the Mac's dispatcher; a bad action
// is refused.
func TestDispatchCommand(t *testing.T) {
	mac := newDB(t)
	c := newClient(t, mac, "http://127.0.0.1:1", "bt1.d-12345678.x")
	c.Now = func() time.Time { return time.Unix(1000, 0) }
	cmd := func(action string) Command {
		b, _ := json.Marshal(CommandPayload{Action: action})
		return Command{ID: "c-1", ProjectKey: "d-12345678/", Kind: CmdDispatch, Payload: b, Created: 1000}
	}
	if res := c.decide(bg, cmd("pause")); res != "dispatcher paused" || !settings.Bool(mac, settings.KeyDispatchPaused, false) {
		t.Fatalf("pause: %q", res)
	}
	if res := c.decide(bg, cmd("resume")); res != "dispatcher resumed" || settings.Bool(mac, settings.KeyDispatchPaused, true) {
		t.Fatalf("resume: %q", res)
	}
	if res := c.decide(bg, cmd("explode")); !strings.HasPrefix(res, "refused") {
		t.Fatalf("bad action: %q", res)
	}
}

// The link state is written on a change, or once a minute while it stays
// the same: not on every request.
func TestLinkWritesOnlyOnChange(t *testing.T) {
	mac := newDB(t)
	c := newClient(t, mac, "http://127.0.0.1:1", "bt1.d-12345678.x")
	now := time.Unix(10_000, 0)
	c.Now = func() time.Time { return now }
	c.link(true, "")
	first := Link(mac).LastOK
	now = now.Add(20 * time.Second)
	c.link(true, "")
	if got := Link(mac).LastOK; !got.Equal(first) {
		t.Fatalf("unchanged state rewritten: %v -> %v", first, got)
	}
	now = now.Add(time.Minute)
	c.link(true, "")
	if got := Link(mac).LastOK; !got.Equal(now) {
		t.Fatalf("not refreshed after a minute: %v", got)
	}
	now = now.Add(time.Second)
	c.link(false, "network error or timeout")
	if st := Link(mac); st.Connected || !st.LastFail.Equal(now) {
		t.Fatalf("change not written: %+v", st)
	}
	c.link(false, "answer cut off") // a different error is a change
	if st := Link(mac); st.Error != "answer cut off" {
		t.Fatalf("error = %q", st.Error)
	}
}
