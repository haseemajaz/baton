package satellite

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/engines"
)

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRedactUploadOffOnlyTotals(t *testing.T) {
	off := Scope{Work: true, Upload: false, Pseudonym: "work-3"}
	cases := []struct {
		kind    string
		payload any
	}{
		{KindItem, ItemPayload{ProjectID: "p1", ID: "T-1", Title: "Secret shop feature"}},
		{KindProject, ProjectPayload{ProjectID: "p1", Name: "shop-backend", Profile: "work"}},
		{KindRun, RunPayload{ProjectID: "p1", ItemID: "T-1", State: "review"}},
		{KindGate, GatePayload{ProjectID: "p1", Passed: true}},
		{KindUsage, map[string]any{"project_id": "p1", "session": "s", "input": 10}},
		{KindSession, map[string]any{"project_id": "p1", "cwd": "/Users/x/work/shop"}},
		{KindBrainEvent, map[string]any{"project_id": "p1", "note": "02_Projects/Shop.md"}},
		{"unknown", map[string]any{"project_id": "p1"}},
	}
	for _, c := range cases {
		if out, ok := Redact(c.kind, mustJSON(t, c.payload), off); ok {
			t.Errorf("%s left the Mac: %s", c.kind, out)
		}
	}
	tot := TotalsPayload{ProjectID: "a1b2c3d4e5", Project: "shop-backend", Day: "2026-12-18", USD: 4.5, Counts: map[string]int{"Ready": 2}}
	out, ok := Redact(KindTotals, mustJSON(t, tot), off)
	if !ok {
		t.Fatal("totals dropped")
	}
	if strings.Contains(string(out), "shop") || strings.Contains(string(out), "a1b2c3d4e5") {
		t.Errorf("totals reveal the project: %s", out)
	}
	var got TotalsPayload
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.Project != "work-3" || got.ProjectID != "work-3" || got.USD != 4.5 || got.Counts["Ready"] != 2 {
		t.Errorf("totals %+v", got)
	}
	if _, ok := Redact(KindTotals, mustJSON(t, tot), Scope{Work: true}); ok {
		t.Error("totals without a pseudonym left the Mac")
	}
	// Private projects and project-less rows pass.
	if _, ok := Redact(KindUsage, mustJSON(t, map[string]any{"input": 1}), Scope{}); !ok {
		t.Error("usage row of a private project dropped")
	}
}

func TestPseudonymStable(t *testing.T) {
	db := newDB(t)
	a1, err := Pseudonym(db, "work", "aaa")
	if err != nil {
		t.Fatal(err)
	}
	b1, _ := Pseudonym(db, "work", "bbb")
	a2, _ := Pseudonym(db, "work", "aaa")
	if a1 != "work-1" || b1 != "work-2" || a2 != a1 {
		t.Errorf("pseudonyms %s %s %s", a1, b1, a2)
	}
}

func TestRedactStripsPathsAndFences(t *testing.T) {
	on := Scope{Work: true, Upload: true, Pseudonym: "work-1"}
	it := ItemPayload{ProjectID: "p1", ID: "D-2", Title: "Pick cache", Status: "Needs decision", Owner: "owner", Size: "m",
		Priority: 1, Tags: []string{"perf"}, Notes: []NotePayload{
			{Key: backlog.KeyContext, Text: "the cache in internal/cache/lru.go is slow"},
			{Key: backlog.KeyContext, Text: "Redis or in-process"},
			{Key: backlog.KeyEvidence, Text: "```go\nfunc x() {}\n```"},
			{Key: backlog.KeyEvidence, Text: `see C:\repo\x.ps1`},
			{Key: backlog.KeyEvidence, Text: "check_run full passed"},
			{Key: backlog.KeyOptions, Text: "(a) Redis; (b) LRU"},
			{Key: backlog.KeyRecommendation, Text: "a"},
			{Key: backlog.KeyBranch, Text: "baton/T-2-x"},
			{Key: backlog.KeyBlocked, Text: "waiting"},
		}}
	raw := mustJSON(t, it)
	// An extra field a caller may add never leaves the Mac.
	raw = json.RawMessage(strings.Replace(string(raw), `{"project_id"`, `{"body":["code line"],"project_id"`, 1))
	out, ok := Redact(KindItem, raw, on)
	if !ok {
		t.Fatal("item dropped with uploads on")
	}
	s := string(out)
	for _, bad := range []string{"lru.go", "func x", "x.ps1", "baton/T-2", "waiting", "code line"} {
		if strings.Contains(s, bad) {
			t.Errorf("%q left the Mac: %s", bad, s)
		}
	}
	var got ItemPayload
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, n := range got.Notes {
		keys = append(keys, n.Key+"="+n.Text)
	}
	want := "Context=Redis or in-process|Evidence=check_run full passed|Options=(a) Redis; (b) LRU|Recommendation=a"
	if strings.Join(keys, "|") != want {
		t.Errorf("notes %v, want %s", keys, want)
	}
	if got.Title != "Pick cache" || got.Owner != "owner" || got.Priority != 1 || got.Tags[0] != "perf" {
		t.Errorf("fields lost: %+v", got)
	}
	run := RunPayload{ProjectID: "p1", Summary: "changed internal/x.go", Reason: "gate failed: ```x```",
		Files: []FileStat{{Path: "internal/x.go", Added: 3}}}
	out, ok = Redact(KindRun, mustJSON(t, run), on)
	if !ok || strings.Contains(string(out), "changed internal") || strings.Contains(string(out), "```") || !strings.Contains(string(out), `"internal/x.go"`) {
		t.Errorf("run %s", out)
	}
	// The withheld reason stays withheld; only the fixed words go (T-85).
	run.Reason, run.Cause, run.Provider = "x/y broke (infrastructure failure; requeued)", dispatch.CauseRequeued, engines.ProfileDeepSeek
	out, ok = Redact(KindRun, mustJSON(t, run), on)
	if !ok || strings.Contains(string(out), "broke") || !strings.Contains(string(out), `"cause":"requeued"`) || !strings.Contains(string(out), `"provider":"deepseek"`) {
		t.Errorf("run with a cause %s", out)
	}
	run.Cause, run.Provider = "secret cause", "secret provider"
	if out, ok = Redact(KindRun, mustJSON(t, run), on); !ok || strings.Contains(string(out), "secret") {
		t.Errorf("free text left the Mac: %s", out)
	}
	gate := `{"project_id":"p1","passed":false,"checks":[{"check":"go test","status":"FAIL","output":"secret_test.go:3"}]}`
	out, ok = Redact(KindGate, json.RawMessage(gate), on)
	if !ok || strings.Contains(string(out), "secret_test") {
		t.Errorf("gate %s", out)
	}
}

// TestPushRedactsWork runs redaction end to end: a work project with
// uploads off reaches the server as totals only, under its pseudonym.
func TestPushRedactsWork(t *testing.T) {
	e := newServerEnv(t)
	var mu sync.Mutex
	var kinds, bodies []string
	e.srv.Ingest = func(_ *sql.Tx, _ string, it BatchItem) error {
		mu.Lock()
		defer mu.Unlock()
		kinds = append(kinds, it.Kind)
		bodies = append(bodies, string(it.Payload))
		return nil
	}
	mac := newDB(t)
	shop := addProject(t, mac, "shop-backend", "work")
	priv := addProject(t, mac, "gamma", "private")
	addItem(t, mac, shop, backlog.Item{Status: backlog.Ready, Title: "Secret shop feature"})
	c := newClient(t, mac, e.ts.URL, e.token)
	for _, it := range []struct {
		kind string
		p    any
	}{
		{KindItem, ItemPayload{ProjectID: shop.ID, ID: "T-1", Title: "Secret shop feature"}},
		{KindProject, ProjectPayload{ProjectID: shop.ID, Name: "shop-backend"}},
		{KindItem, ItemPayload{ProjectID: priv.ID, ID: "T-9", Title: "private item"}},
		{KindItem, ItemPayload{ProjectID: "gone", ID: "T-1", Title: "unknown project"}},
	} {
		if err := c.Outbox.Enqueue(it.kind, it.p); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Push(context.Background()); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(bodies, "\n")
	if strings.Contains(all, "shop") || strings.Contains(all, shop.ID) || strings.Contains(all, "unknown project") {
		t.Errorf("server received:\n%s", all)
	}
	if strings.Join(kinds, ",") != "item,totals" || !strings.Contains(all, "private item") || !strings.Contains(all, `"work-1"`) {
		t.Errorf("kinds %v:\n%s", kinds, all)
	}

	// With uploads on, the item goes up under its real name.
	if err := SetUpload(mac, testCfg, shop, true); err != nil {
		t.Fatal(err)
	}
	if err := c.Outbox.Enqueue(KindItem, ItemPayload{ProjectID: shop.ID, ID: "T-1", Title: "Secret shop feature"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Push(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(bodies, "\n"), "Secret shop feature") {
		t.Error("item of an upload-on project not sent")
	}
	if err := SetUpload(mac, testCfg, priv, true); err == nil {
		t.Error("upload switch accepted for a private project")
	}
}

// Run file names (2026-12-19): kept for a private project and a work
// project with uploads on, never for one with uploads off.
func TestRedactRunFiles(t *testing.T) {
	run := json.RawMessage(`{"project_id":"p1","run_id":"r-1","state":"review","files":[{"path":"internal/x.go","added":3,"deleted":1}]}`)
	tests := []struct {
		name string
		sc   Scope
		want bool // files present
		sent bool
	}{
		{"private", Scope{}, true, true},
		{"work upload on", Scope{Work: true, Upload: true, Pseudonym: "work-1"}, true, true},
		{"work upload off", Scope{Work: true, Pseudonym: "work-1"}, false, false},
	}
	for _, tt := range tests {
		out, ok := Redact(KindRun, run, tt.sc)
		if ok != tt.sent || strings.Contains(string(out), "internal/x.go") != tt.want {
			t.Errorf("%s: ok=%v out=%s", tt.name, ok, out)
		}
	}
	if filesAllowed(Scope{Work: true}) || !filesAllowed(Scope{Work: true, Upload: true}) || !filesAllowed(Scope{}) {
		t.Error("filesAllowed")
	}
}
