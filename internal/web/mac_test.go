package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"baton/internal/satellite"
)

// macEnv is a server with a paired Mac that sent one project (items, a run
// in review with file stats, a gate) and one totals-only work project.
type macEnv struct {
	s      *Server
	device string
	pid    string // the Mac project's server id
	now    time.Time
}

func newMacEnv(t *testing.T) *macEnv {
	t.Helper()
	s, _ := newServer(t)
	// Midday today, not the wall clock: the fixture's run starts an hour
	// earlier, which right after midnight is yesterday on the Timeline.
	y, m, d := time.Now().Date()
	now := fixedNow(s, time.Date(y, m, d, 12, 0, 0, 0, time.Local))
	serverRole(t, s)
	s.Identity = func(*http.Request) (string, bool) { return "owner@example.com", true }
	s.Sat = &satellite.Server{DB: s.DB, Cfg: s.Cfg, Now: s.Now}
	dev, _, err := s.Sat.PairDevice("Mac")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE devices SET last_seen = ? WHERE id = ?`, now.Add(-10*time.Second).Unix(), dev); err != nil {
		t.Fatal(err)
	}
	put := func(kind string, v any) {
		b, _ := json.Marshal(v)
		storeSat(t, s.DB, dev, satellite.BatchItem{Kind: kind, Payload: b}, now)
	}
	put(satellite.KindProject, satellite.ProjectPayload{ProjectID: "shop-1", Name: "shop", Profile: "yonder", Home: "mac", Upload: true})
	// The satellite server records the project key with the project item.
	if _, err := s.DB.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, 'shop-1', '')`, dev+"/shop-1", dev); err != nil {
		t.Fatal(err)
	}
	put(satellite.KindItem, satellite.ItemPayload{ProjectID: "shop-1", ID: "T-1", Title: "Fix checkout", Status: "Ready", Owner: "agent", Size: "s"})
	put(satellite.KindItem, satellite.ItemPayload{ProjectID: "shop-1", ID: "T-2", Title: "Add export", Status: "In review"})
	put(satellite.KindItem, satellite.ItemPayload{ProjectID: "shop-1", ID: "D-1", Title: "Which carrier?", Status: "Needs decision",
		Notes: []satellite.NotePayload{{Key: "Options", Text: "(a) DHL (b) PPL"}, {Key: "Recommendation", Text: "(a)"}}})
	put(satellite.KindRun, satellite.RunPayload{ProjectID: "shop-1", ItemID: "T-2", RunID: "r-9", Tool: "claude", Model: "sonnet", State: "review",
		Summary: "Added CSV export", Started: now.Add(-time.Hour).Unix(), Ended: now.Add(-50 * time.Minute).Unix(), USD: 1.5,
		Files: []satellite.FileStat{{Path: "export.go", Added: 40, Deleted: 2}}})
	put(satellite.KindGate, satellite.GatePayload{ProjectID: "shop-1", At: now.Add(-50 * time.Minute).Unix(), Mode: "full", Passed: true,
		Checks: []satellite.GateCheck{{Check: "go test", Status: "ok"}}})
	put(satellite.KindTotals, satellite.TotalsPayload{ProjectID: "yonder-3", Project: "yonder-3", Day: now.Format("2006-01-02"), USD: 4.25,
		Counts: map[string]int{"Ready": 2, "Needs decision": 1}})
	return &macEnv{s: s, device: dev, pid: satellite.MacProjectID(dev, "shop-1"), now: now}
}

func TestServerListsMacProjects(t *testing.T) {
	e := newMacEnv(t)
	h := e.s.Handler()
	// Board: the Mac's items, marked with the device.
	items := list(t, getJSON(t, h, "/api/backlog")["items"])
	var mine []map[string]any
	for _, v := range items {
		if obj(v)["project_id"] == e.pid {
			mine = append(mine, obj(v))
		}
	}
	if len(mine) != 3 || mine[0]["where"] != "Mac" || mine[0]["project"] != "shop" {
		t.Fatalf("mac items = %v", mine)
	}
	if only := list(t, getJSON(t, h, "/api/backlog?project="+e.pid+"&status=needs_decision")["items"]); len(only) != 1 || obj(only[0])["kind"] != "decision" {
		t.Fatalf("filtered = %v", only)
	}
	// Overview: the project card and the totals-only card (no titles).
	cards := map[string]map[string]any{}
	for _, v := range list(t, getJSON(t, h, "/api/overview")["projects"]) {
		cards[obj(v)["name"].(string)] = obj(v)
	}
	shop, workp := cards["shop"], cards["yonder-3"]
	if shop == nil || shop["home"] != "mac" || shop["where"] != "Mac" || shop["decisions"] != 1.0 || shop["online"] != true {
		t.Fatalf("shop card = %v", shop)
	}
	if workp == nil || workp["totals_only"] != true || workp["current"] != nil {
		t.Fatalf("totals-only card = %v", workp)
	}
	tot := obj(workp["totals"])
	if tot["usd"] != 4.25 || obj(tot["counts"])["ready"] != 2.0 || workp["decisions"] != 1.0 {
		t.Fatalf("totals = %v", tot)
	}
	// Needs you: the Mac's decision and its run waiting for review.
	ny := getJSON(t, h, "/api/needs-you")
	found := false
	for _, d := range list(t, ny["decisions"]) {
		if obj(d)["project_id"] == e.pid && obj(d)["where"] == "Mac" && len(list(t, obj(d)["options"])) == 2 {
			found = true
		}
	}
	if !found {
		t.Fatalf("decisions = %v", ny["decisions"])
	}
	revs := list(t, ny["reviews"])
	if len(revs) != 1 || obj(revs[0])["item_id"] != "T-2" || obj(revs[0])["where"] != "Mac" {
		t.Fatalf("reviews = %v", revs)
	}
	// Review: metadata only, the diff stays on the Mac.
	rv := getJSON(t, h, "/api/reviews/"+e.pid+"/T-2")
	if rv["diff_on_mac"] != true || rv["diff"] != "" || len(list(t, rv["files"])) != 1 || !strings.Contains(rv["gates"].(string), "go test") {
		t.Fatalf("review = %v", rv)
	}
	// Project detail and Timeline.
	d := getJSON(t, h, "/api/projects/"+e.pid)
	if d["home"] != "mac" || len(list(t, d["runs"])) != 1 || len(list(t, d["gate_runs"])) != 1 {
		t.Fatalf("detail = %v", d)
	}
	days := list(t, getJSON(t, h, "/api/timeline?days=2")["days"])
	runs := list(t, obj(days[len(days)-1])["runs"])
	if len(runs) != 1 || obj(runs[0])["where"] != "Mac" {
		t.Fatalf("timeline runs = %v", runs)
	}
}

func TestMacActionsBecomeCommands(t *testing.T) {
	e := newMacEnv(t)
	h := e.s.Handler()
	rec := send(t, h, "POST", "/api/decisions/"+e.pid+"/D-1", `{"answer":"(a) DHL"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("decide %d %s", rec.Code, rec.Body)
	}
	var res struct {
		Queued  bool            `json:"queued"`
		Command *macCommandJSON `json:"command"`
		Message string          `json:"message"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || !res.Queued || res.Command.State != "queued" || res.Command.Waiting {
		t.Fatalf("decide answer = %s", rec.Body)
	}
	// A double click: the identical decide is still queued, so it is reused.
	again := send(t, h, "POST", "/api/decisions/"+e.pid+"/D-1", `{"answer":"(a) DHL"}`, nil)
	var res2 struct{ Command *macCommandJSON }
	if err := json.Unmarshal(again.Body.Bytes(), &res2); err != nil || res2.Command == nil || res2.Command.ID != res.Command.ID {
		t.Fatalf("double click created %s", again.Body)
	}
	var n int
	_ = e.s.DB.QueryRow(`SELECT COUNT(*) FROM sat_commands WHERE kind = 'decide'`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d decide commands", n)
	}
	var kind, payload, key string
	if err := e.s.DB.QueryRow(`SELECT kind, payload, project_key FROM sat_commands WHERE id = ?`, res.Command.ID).Scan(&kind, &payload, &key); err != nil {
		t.Fatal(err)
	}
	if kind != satellite.CmdDecide || key != e.device+"/shop-1" || !strings.Contains(payload, `"answer":"(a) DHL"`) {
		t.Fatalf("command %s %s %s", kind, key, payload)
	}
	// The Board shows the command's state on the item; after the Mac's ack it is applied.
	cmdOf := func(id string) map[string]any {
		for _, v := range list(t, getJSON(t, h, "/api/backlog?project="+e.pid)["items"]) {
			if obj(v)["id"] == id {
				return obj(obj(v)["command"])
			}
		}
		return nil
	}
	if c := cmdOf("D-1"); c["state"] != "queued" {
		t.Fatalf("board command = %v", c)
	}
	if _, err := e.s.DB.Exec(`UPDATE sat_commands SET acked = ?, result = 'D-1 decided: (a) DHL' WHERE id = ?`, e.now.Unix(), res.Command.ID); err != nil {
		t.Fatal(err)
	}
	if c := cmdOf("D-1"); c["state"] != "applied" {
		t.Fatalf("after ack = %v", c)
	}
	// Other actions map to their command kinds.
	for _, tc := range []struct{ method, path, body, kind string }{
		{"POST", "/api/items/" + e.pid + "/T-1/move", `{"status":"in_progress"}`, satellite.CmdMove},
		{"POST", "/api/items/" + e.pid + "/T-1/comments", `{"text":"use the small icon"}`, satellite.CmdComment},
		{"POST", "/api/runs/" + e.pid + "/T-1", `{}`, satellite.CmdRun},
		{"POST", "/api/reviews/" + e.pid + "/T-2/merge", `{}`, satellite.CmdMerge},
		{"POST", "/api/reviews/" + e.pid + "/T-2/send-back", `{"feedback":"add a test"}`, satellite.CmdSendBack},
		{"POST", "/api/reviews/" + e.pid + "/T-2/discard", `{"reason":"not needed"}`, satellite.CmdDiscard},
	} {
		rec := send(t, h, tc.method, tc.path, tc.body, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", tc.path, rec.Code, rec.Body)
		}
		var got struct{ Command macCommandJSON }
		_ = json.Unmarshal(rec.Body.Bytes(), &got)
		if got.Command.Kind != tc.kind {
			t.Fatalf("%s queued %q, want %q", tc.path, got.Command.Kind, tc.kind)
		}
	}
	// An ungated merge is never queued for a Mac (T-69): it is confirmed on the Mac itself.
	var before, after int
	_ = e.s.DB.QueryRow(`SELECT COUNT(*) FROM sat_commands`).Scan(&before)
	if rec := send(t, h, "POST", "/api/reviews/"+e.pid+"/T-2/merge", `{"ungated":"0123456789abcdef0123456789abcdef01234567"}`, nil); rec.Code != http.StatusConflict {
		t.Fatalf("ungated merge for a Mac: %d %s", rec.Code, rec.Body)
	}
	_ = e.s.DB.QueryRow(`SELECT COUNT(*) FROM sat_commands`).Scan(&after)
	if after != before {
		t.Fatal("an ungated merge was queued for the Mac")
	}
	var to string
	_ = e.s.DB.QueryRow(`SELECT json_extract(payload, '$.to') FROM sat_commands WHERE kind = 'move'`).Scan(&to)
	if to != "In progress" {
		t.Fatalf("move to %q", to)
	}
	// An item the Mac never sent is refused; so is a write without the owner.
	if rec := send(t, h, "POST", "/api/runs/"+e.pid+"/T-99", `{}`, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown item: %d", rec.Code)
	}
	e.s.Identity = func(*http.Request) (string, bool) { return "", false }
	if rec := send(t, h, "POST", "/api/runs/"+e.pid+"/T-1", `{}`, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("no identity: %d", rec.Code)
	}
}

func TestMacOfflineAndTotalsOnly(t *testing.T) {
	e := newMacEnv(t)
	if _, err := e.s.DB.Exec(`UPDATE devices SET last_seen = ? WHERE id = ?`, e.now.Add(-time.Hour).Unix(), e.device); err != nil {
		t.Fatal(err)
	}
	h := e.s.Handler()
	rec := send(t, h, "POST", "/api/runs/"+e.pid+"/T-1", `{}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "offline") || !strings.Contains(rec.Body.String(), `"waiting":true`) {
		t.Fatalf("offline run: %d %s", rec.Code, rec.Body)
	}
	// Totals-only projects take no commands.
	tid := satellite.MacProjectID(e.device, "yonder-3")
	if rec := send(t, h, "POST", "/api/decisions/"+tid+"/D-1", `{"answer":"x"}`, nil); rec.Code != http.StatusConflict {
		t.Fatalf("totals-only decide: %d %s", rec.Code, rec.Body)
	}
	// Dispatch pause for the Mac, and a moved project disappears from the lists.
	rec = send(t, h, "POST", "/api/devices/"+e.device+"/dispatch/pause", `{}`, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"kind":"dispatch"`) {
		t.Fatalf("dispatch pause: %d %s", rec.Code, rec.Body)
	}
	if _, err := e.s.DB.Exec(`UPDATE project_keys SET project_id = 'srv-shop' WHERE key = ?`, e.device+"/shop-1"); err != nil {
		t.Fatal(err)
	}
	for _, v := range list(t, getJSON(t, h, "/api/backlog")["items"]) {
		if obj(v)["project_id"] == e.pid {
			t.Fatal("moved project still listed from the Mac")
		}
	}
}

// The local role never shows satellite data, even with rows present.
func TestLocalRoleIgnoresMacProjects(t *testing.T) {
	e := newMacEnv(t)
	e.s.Cfg.Role = "local"
	for _, v := range list(t, getJSON(t, e.s.Handler(), "/api/backlog")["items"]) {
		if obj(v)["where"] != nil {
			t.Fatalf("local role listed %v", v)
		}
	}
}
