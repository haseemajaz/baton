package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/planlimits"
	"baton/internal/satellite"
	"baton/internal/settings"
	"baton/internal/spending"
)

// send issues a JSON write with optional extra headers.
func send(t *testing.T, h http.Handler, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:7420"+path, strings.NewReader(body))
	req.Host = "127.0.0.1:7420"
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const goodLimits = `{"daily_usd":40,"cap_usd":{"s":2,"m":8,"l":15},"codex_runs_per_day":4,"monthly_usd":500}`

func TestSpendingSettingsValidationAndEffect(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	h := s.Handler()
	v := getJSON(t, h, "/api/settings/spending")
	wantKeys(t, "SpendingSettings", v, "defaults editable effective month_missing projects ranges readonly_reason source spend time_zone")
	if v["source"] != spending.SourceConfig || obj(v["effective"])["daily_usd"] != 50.0 || v["editable"] != true {
		t.Fatalf("initial = %v", v)
	}
	tests := []struct {
		name, body string
		code       int
	}{
		{"cap above daily", `{"daily_usd":10,"cap_usd":{"s":2,"m":8,"l":15},"codex_runs_per_day":4,"monthly_usd":0}`, http.StatusBadRequest},
		{"negative", `{"daily_usd":-1,"cap_usd":{"s":2,"m":8,"l":15},"codex_runs_per_day":4,"monthly_usd":0}`, http.StatusBadRequest},
		{"insane", `{"daily_usd":40,"cap_usd":{"s":2,"m":8,"l":15},"codex_runs_per_day":9999,"monthly_usd":0}`, http.StatusBadRequest},
		{"not json", `daily=40`, http.StatusBadRequest},
		{"valid", goodLimits, http.StatusOK},
	}
	for _, tt := range tests {
		if rec := send(t, h, "PUT", "/api/settings/spending", tt.body, nil); rec.Code != tt.code {
			t.Fatalf("%s: %d %s", tt.name, rec.Code, rec.Body)
		}
	}
	// The dispatcher's status uses the new values at once.
	d := getJSON(t, h, "/api/dispatch")
	if d["budget_usd"] != 40.0 || d["codex_limit"] != 4.0 || d["month_budget_usd"] != 500.0 {
		t.Fatalf("dispatch = %v", d)
	}
	evs, err := events.List(s.DB, time.Time{}, 0)
	if err != nil || len(evs) == 0 {
		t.Fatalf("events %v %v", evs, err)
	}
	last := evs[len(evs)-1]
	for _, e := range evs {
		if e.Kind == "settings" {
			last = e
		}
	}
	if last.Kind != "settings" || !strings.Contains(last.Text, "by local") || !strings.Contains(last.Text, "daily $50.00 -> $40.00") ||
		!strings.Contains(last.Text, "monthly $300.00 -> $500.00") {
		t.Fatalf("audit event = %+v", last)
	}
	// DELETE goes back to the config defaults.
	if rec := send(t, h, "DELETE", "/api/settings/spending", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("delete %d %s", rec.Code, rec.Body)
	}
	if l, src := spending.Effective(s.DB, s.Cfg); src != spending.SourceConfig || l.DailyUSD != 50 {
		t.Fatalf("after delete %+v %s", l, src)
	}
}

func TestSpendingSettingsAuthz(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	serverRole(t, s)
	h := s.Handler()
	// Server role without the owner's identity: refused, nothing stored.
	if rec := send(t, h, "PUT", "/api/settings/spending", goodLimits, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("no identity: %d %s", rec.Code, rec.Body)
	}
	s.Identity = func(*http.Request) (string, bool) { return "", false }
	if rec := send(t, h, "PUT", "/api/settings/spending", goodLimits, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("service identity: %d", rec.Code)
	}
	if _, ok := spending.Override(s.DB); ok {
		t.Fatal("override stored without the owner")
	}
	// Cross-origin and non-JSON writes are refused by the guard.
	s.Identity = func(*http.Request) (string, bool) { return "owner@example.com", true }
	if rec := send(t, h, "PUT", "/api/settings/spending", goodLimits, map[string]string{"Origin": "https://evil.example"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin: %d", rec.Code)
	}
	if rec := send(t, h, "PUT", "/api/settings/spending", goodLimits, map[string]string{"Content-Type": "text/plain"}); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain: %d", rec.Code)
	}
	if rec := send(t, h, "PUT", "/api/settings/spending", goodLimits, nil); rec.Code != http.StatusOK {
		t.Fatalf("The owner: %d %s", rec.Code, rec.Body)
	}
	evs, _ := events.List(s.DB, time.Time{}, 0)
	found := false
	for _, e := range evs {
		found = found || (e.Kind == "settings" && strings.Contains(e.Text, "by owner@example.com"))
	}
	if !found {
		t.Fatalf("no audit event naming the owner: %+v", evs)
	}
	// A satellite never edits: the server owns the pool.
	s.Cfg.Role = config.RoleSatellite
	if rec := send(t, h, "PUT", "/api/settings/spending", goodLimits, nil); rec.Code != http.StatusConflict {
		t.Fatalf("satellite: %d", rec.Code)
	}
	if v := getJSON(t, h, "/api/settings/spending"); v["editable"] != false {
		t.Fatalf("satellite editable: %v", v)
	}
}

type fakeRemote struct {
	runs []string
	err  error
}

func (f *fakeRemote) Run(context.Context, dispatch.RemoteRequest) (dispatch.RemoteResult, error) {
	return dispatch.RemoteResult{}, errors.New("not here")
}
func (f *fakeRemote) Alive(context.Context) ([]string, error) { return f.runs, f.err }
func (f *fakeRemote) Cancel(context.Context, string) error    { return nil }
func (f *fakeRemote) Release(context.Context, string) error   { return nil }

func TestSystemLinksServer(t *testing.T) {
	s, _ := newServer(t)
	now := fixedNow(s, time.Now())
	serverRole(t, s)
	sat := &satellite.Server{DB: s.DB, Cfg: s.Cfg, Now: s.Now}
	onID, _, _ := sat.PairDevice("Mac")
	offID, _, _ := sat.PairDevice("Old Mac")
	if _, err := s.DB.Exec(`UPDATE devices SET last_seen = ? WHERE id = ?`, now.Add(-12*time.Second).Unix(), onID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE devices SET last_seen = ? WHERE id = ?`, now.Add(-3*time.Hour).Unix(), offID); err != nil {
		t.Fatal(err)
	}
	links := func() map[string]any { return obj(getJSON(t, s.Handler(), "/api/system")["links"]) }
	l := links()
	sats := map[string]map[string]any{}
	for _, v := range list(t, l["satellites"]) {
		sats[obj(v)["name"].(string)] = obj(v)
	}
	if len(sats) != 2 || sats["Mac"]["online"] != true || sats["Old Mac"]["online"] != false || sats["Old Mac"]["last_seen"] == nil {
		t.Fatalf("satellites = %v", sats)
	}
	if r := obj(l["runner"]); r["state"] != RunnerOff {
		t.Fatalf("no runner = %v", r)
	}
	// A runner that answers is on; one that does not is unreachable (after the cache).
	s.Dispatcher = &dispatch.Dispatcher{DB: s.DB, Cfg: s.Cfg, Remote: &fakeRemote{runs: []string{"r-1"}}}
	s.Cfg.Server.RunnerSocket = filepath.Join(t.TempDir(), "absent.sock")
	s.probe = runnerProbe{}
	if r := obj(links()["runner"]); r["state"] != RunnerOff {
		t.Fatalf("missing socket = %v", r)
	}
	s.Cfg.Server.RunnerSocket = ""
	s.probe = runnerProbe{}
	if r := obj(links()["runner"]); r["state"] != RunnerOn || r["detail"] != "1 run" {
		t.Fatalf("answering runner = %v", r)
	}
	s.Dispatcher.Remote = &fakeRemote{err: errors.New("dial: connection refused")}
	if r := obj(links()["runner"]); r["state"] != RunnerOn {
		t.Fatalf("cached probe = %v", r)
	}
	s.probe = runnerProbe{}
	if r := obj(links()["runner"]); r["state"] != RunnerUnreachable {
		t.Fatalf("silent runner = %v", r)
	}
	if getJSON(t, s.Handler(), "/api/system")["where"] != WhereVM {
		t.Fatal("server is not the VM")
	}
}

func TestSystemLinksSatellite(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	s.Cfg.Role = config.RoleSatellite
	s.Cfg.Satellite.Device = "Mac"
	srv := obj(obj(getJSON(t, s.Handler(), "/api/system")["links"])["server"])
	if srv["state"] != "unknown" {
		t.Fatalf("fresh = %v", srv)
	}
	if err := settings.Set(s.DB, "sat_link_ok_at", "100"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(s.DB, "sat_link_failed_at", "200"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(s.DB, "sat_link_error", "network error or timeout"); err != nil {
		t.Fatal(err)
	}
	srv = obj(obj(getJSON(t, s.Handler(), "/api/system")["links"])["server"])
	if srv["state"] != "unreachable" || srv["error"] != "network error or timeout" {
		t.Fatalf("after failure = %v", srv)
	}
	if err := settings.Set(s.DB, "sat_link_ok_at", "300"); err != nil {
		t.Fatal(err)
	}
	srv = obj(obj(getJSON(t, s.Handler(), "/api/system")["links"])["server"])
	if srv["state"] != "connected" {
		t.Fatalf("after success = %v", srv)
	}
}

func TestPlanLimitsEndpoint(t *testing.T) {
	s, _ := newServer(t)
	now := fixedNow(s, time.Now())
	serverRole(t, s)
	sat := &satellite.Server{DB: s.DB, Cfg: s.Cfg, Now: s.Now}
	dev, _, _ := sat.PairDevice("Mac")
	reset := now.Add(time.Hour).Unix()
	for _, r := range []planlimits.Reading{
		{Tool: "claude", Source: dev, Via: planlimits.ViaStatusLine, At: now.Unix(),
			Windows: []planlimits.Window{{Name: "five_hour", UsedPct: 92, WindowMin: 300, ResetsAt: reset}, {Name: "weekly", UsedPct: 30, WindowMin: 10080, ResetsAt: now.Add(-time.Minute).Unix()}}},
		{Tool: "codex", LimitID: "codex", Via: planlimits.ViaCodexLog, At: now.Unix(), Windows: []planlimits.Window{{Name: "five_hour", UsedPct: 14, WindowMin: 300, ResetsAt: reset}}},
	} {
		if err := planlimits.Record(s.DB, r, now); err != nil {
			t.Fatal(err)
		}
	}
	v := getJSON(t, s.Handler(), "/api/plan-limits")
	wantKeys(t, "PlanLimits", v, "block_pct notes readings waits warn_pct")
	rs := list(t, v["readings"])
	if len(rs) != 2 || obj(rs[0])["where"] != "Mac" || obj(rs[1])["where"] != WhereVM {
		t.Fatalf("readings = %v", rs)
	}
	ws := list(t, obj(rs[0])["windows"])
	if obj(ws[0])["reset"] != false || obj(ws[1])["reset"] != true {
		t.Fatalf("windows = %v", ws)
	}
	waits := list(t, v["waits"])
	if len(waits) != 1 || obj(waits[0])["tool"] != "claude" || obj(waits[0])["where"] != "Mac" {
		t.Fatalf("waits = %v", waits)
	}
	d := getJSON(t, s.Handler(), "/api/dispatch")
	if !strings.Contains(d["reason"].(string), "claude waits for the plan limit") || len(list(t, d["plan_waits"])) != 1 {
		t.Fatalf("dispatch = %v", d)
	}
	b, _ := json.Marshal(v["notes"])
	if !strings.Contains(string(b), "claude -p") {
		t.Fatalf("notes = %s", b)
	}

	// Clear: The owner removes the Mac's reading; it is audited and the wait is gone.
	h := s.Handler()
	body := `{"tool":"claude","source":"` + dev + `","limit_id":""}`
	s.Identity = func(*http.Request) (string, bool) { return "", false }
	if rec := send(t, h, "POST", "/api/plan-limits/clear", body, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("clear without the owner: %d", rec.Code)
	}
	s.Identity = func(*http.Request) (string, bool) { return "owner@example.com", true }
	if rec := send(t, h, "POST", "/api/plan-limits/clear", body, nil); rec.Code != http.StatusOK {
		t.Fatalf("clear: %d %s", rec.Code, rec.Body)
	}
	if rec := send(t, h, "POST", "/api/plan-limits/clear", body, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("clear twice: %d", rec.Code)
	}
	if w := list(t, getJSON(t, h, "/api/plan-limits")["waits"]); len(w) != 0 {
		t.Fatalf("waits after clear = %v", w)
	}
	var audit string
	if err := s.DB.QueryRow(`SELECT text FROM events WHERE text LIKE 'plan-limit reading%'`).Scan(&audit); err != nil ||
		!strings.Contains(audit, "claude from Mac cleared by owner@example.com") {
		t.Fatalf("audit = %q, %v", audit, err)
	}
}
