package web

import (
	"bufio"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/retro"
	"baton/internal/state"
	"baton/internal/usage"
)

func newServer(t *testing.T) (*Server, projects.Project) {
	t.Helper()
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(dir, "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo := filepath.Join(dir, "work", "alpha")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	p := projects.Project{ID: projects.ID(repo), Path: repo, Name: "alpha", Profile: "yonder", Track: projects.TrackTracked, BrainNote: "02_Projects/Alpha.md"}
	if _, err := projects.Sync(db, []projects.Project{p}); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetTrack(db, p.ID, projects.TrackTracked); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetBrainNote(db, p.ID, p.BrainNote); err != nil {
		t.Fatal(err)
	}
	vault := filepath.Join(dir, "vault")
	if err := os.MkdirAll(filepath.Join(vault, "02_Projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, "02_Projects/Alpha.md"), []byte("# Alpha\n\n## Status\nRunning.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v := brain.Vault{Root: vault, LockDir: filepath.Join(dir, "locks")}
	cfg := config.Default()
	cfg.WorkProfileName, cfg.RestrictedTerms, cfg.OwnerHandle = "yonder", []string{"yonder"}, "alex" // the owner's setup
	cfg.DataDir, cfg.BatonRepo = dir, filepath.Join(dir, "baton")
	s := &Server{DB: db, Cfg: cfg, Vault: v, Prices: usage.SeedPrices(),
		OnDecide: actions.BrainDecisionHook(v, func() string { return "2026-12-18" })}
	d := actions.Deps{DB: db}
	if _, err := actions.Add(d, p, backlog.Item{Kind: backlog.KindDecision, Status: backlog.NeedsDecision, Title: "Pick DB",
		Notes: []backlog.Note{{Key: "Context", Text: "need storage"}, {Key: "Options", Text: "(a) SQLite (b) Postgres"}, {Key: "Recommendation", Text: "(a)"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := actions.Add(d, p, backlog.Item{Title: "Write tests", Status: backlog.InProgress}); err != nil {
		t.Fatal(err)
	}
	return s, p
}

func do(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:7420"+path, strings.NewReader(body))
	req.Host = "127.0.0.1:7420"
	if method == "POST" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestOverviewShape(t *testing.T) {
	s, _ := newServer(t)
	rec := do(t, s.Handler(), "GET", "/api/overview", "")
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var v struct {
		Pulse    map[string]any   `json:"pulse"`
		Center   map[string]any   `json:"center"`
		Projects []map[string]any `json:"projects"`
		Quiet    int              `json:"quiet"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Center["decisions_waiting"].(float64) != 1 || len(v.Projects) != 1 {
		t.Fatalf("overview: %s", rec.Body)
	}
	cur := v.Projects[0]["current"].(map[string]any)
	if cur["title"] != "Write tests" {
		t.Fatalf("current: %v", cur)
	}
}

func TestNeedsYouParsesOptions(t *testing.T) {
	s, _ := newServer(t)
	rec := do(t, s.Handler(), "GET", "/api/needs-you", "")
	var v struct {
		Decisions []decisionJSON `json:"decisions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || len(v.Decisions) != 1 {
		t.Fatalf("%v %s", err, rec.Body)
	}
	if got := v.Decisions[0].Options; len(got) != 2 || got[0] != "(a) SQLite" || got[1] != "(b) Postgres" {
		t.Fatalf("options = %q", got)
	}
}

func TestDecideEndpointWritesBacklogAndBrain(t *testing.T) {
	s, p := newServer(t)
	rec := do(t, s.Handler(), "POST", "/api/decisions/"+p.ID+"/D-1", `{"answer":"(a) SQLite"}`)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "warning") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	b, _ := os.ReadFile(filepath.Join(p.Path, "BACKLOG.md"))
	if !strings.Contains(string(b), "Decision: (a) SQLite") {
		t.Fatalf("backlog:\n%s", b)
	}
	n, _ := os.ReadFile(filepath.Join(s.Vault.Root, "02_Projects/Alpha.md"))
	if !strings.Contains(string(n), "## Decisions") || !strings.Contains(string(n), "D-1 Pick DB: (a) SQLite") {
		t.Fatalf("brain note:\n%s", n)
	}
}

func TestAddAndMoveItem(t *testing.T) {
	s, p := newServer(t)
	h := s.Handler()
	rec := do(t, h, "POST", "/api/items", `{"project":"`+p.ID+`","title":"New thing","kind":"task","priority":"p2","tags":["x"],"owner":null,"size":"s"}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"id":"T-2"`) {
		t.Fatalf("add: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, h, "POST", "/api/items/"+p.ID+"/T-2/move", `{"status":"done","note":"Evidence: ok"}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"status":"done"`) {
		t.Fatalf("move: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, h, "GET", "/api/backlog?status=done", "")
	if !strings.Contains(rec.Body.String(), "New thing") {
		t.Fatalf("backlog: %s", rec.Body)
	}
}

func TestRejectsForeignOrigin(t *testing.T) {
	s, p := newServer(t)
	req := httptest.NewRequest("POST", "http://127.0.0.1:7420/api/decisions/"+p.ID+"/D-1", strings.NewReader(`{"answer":"x"}`))
	req.Host = "127.0.0.1:7420"
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("got %d", rec.Code)
	}
	req = httptest.NewRequest("GET", "http://evil.example/api/overview", nil)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("DNS-rebinding host accepted: %d", rec.Code)
	}
}

func TestSSEDeliversEvent(t *testing.T) {
	s, p := newServer(t)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/api/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	rd := bufio.NewReader(resp.Body)
	if _, err := rd.ReadString('\n'); err != nil { // ": connected"
		t.Fatal(err)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = events.Record(s.DB, "gate", p.ID, "fast check failed")
	}()
	deadline := time.After(3 * time.Second)
	got := make(chan string, 1)
	go func() {
		for {
			line, err := rd.ReadString('\n')
			if err != nil {
				return
			}
			if strings.HasPrefix(line, "event: ") {
				got <- strings.TrimSpace(strings.TrimPrefix(line, "event: "))
				return
			}
		}
	}()
	select {
	case k := <-got:
		if k != "gate_fail" {
			t.Fatalf("kind = %s", k)
		}
	case <-deadline:
		t.Fatal("no SSE event")
	}
}

func TestSPAFallback(t *testing.T) {
	s, _ := newServer(t)
	rec := do(t, s.Handler(), "GET", "/board", "")
	if _, err := os.Stat("dist/index.html"); err != nil { // no make ui yet, as in an agent's clone
		if rec.Code != 404 || !strings.Contains(rec.Body.String(), "make ui") {
			t.Fatalf("spa without a built UI: %d %s", rec.Code, rec.Body.String())
		}
	} else if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<") {
		t.Fatalf("spa: %d", rec.Code)
	}
	if rec := do(t, s.Handler(), "GET", "/api/nope", ""); rec.Code != 404 {
		t.Fatalf("unknown api: %d", rec.Code)
	}
}

func TestSplitOptions(t *testing.T) {
	for in, want := range map[string]int{"(a) x; (b) y; (c) z": 3, "(a) only": 1, "free text": 1, "": 0, "(a) use f(x) here (b) no": 2} {
		if got := splitOptions(in); len(got) != want {
			t.Errorf("%q -> %q", in, got)
		}
	}
}

func TestWriteGuard(t *testing.T) {
	tests := []struct {
		name     string
		origin   string
		fetch    string // Sec-Fetch-Site
		ctype    string
		wantCode int
	}{
		{"own origin", "http://127.0.0.1:7420", "same-origin", "application/json", 200},
		{"own origin localhost", "http://localhost:7420", "same-origin", "application/json; charset=utf-8", 200},
		{"vite dev proxy", "http://127.0.0.1:7421", "same-origin", "application/json", 200},
		{"cli without origin", "", "", "application/json", 200},
		{"other loopback port", "http://localhost:3000", "cross-site", "application/json", 403},
		{"other loopback port 127", "http://127.0.0.1:5173", "same-site", "application/json", 403},
		{"https own port", "https://127.0.0.1:7420", "same-origin", "application/json", 403},
		{"no origin but browser fetch", "", "cross-site", "application/json", 403},
		{"no origin same-origin fetch", "", "same-origin", "application/json", 403},
		{"form post", "http://127.0.0.1:7420", "same-origin", "application/x-www-form-urlencoded", 415},
		{"text plain", "", "", "text/plain", 415},
		{"no content type", "", "", "", 415},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, p := newServer(t)
			req := httptest.NewRequest("POST", "http://127.0.0.1:7420/api/items", strings.NewReader(`{"project":"`+p.ID+`","title":"x"}`))
			req.Host = "127.0.0.1:7420"
			for k, v := range map[string]string{"Origin": tc.origin, "Sec-Fetch-Site": tc.fetch, "Content-Type": tc.ctype} {
				if v != "" {
					req.Header.Set(k, v)
				}
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("got %d %s, want %d", rec.Code, rec.Body, tc.wantCode)
			}
		})
	}
}

func TestWriteGuardUsesServerPort(t *testing.T) {
	s, p := newServer(t)
	s.Port = 7500
	for origin, want := range map[string]int{"http://127.0.0.1:7500": 200, "http://127.0.0.1:7420": 403} {
		req := httptest.NewRequest("POST", "http://127.0.0.1:7500/api/items", strings.NewReader(`{"project":"`+p.ID+`","title":"x"}`))
		req.Host = "127.0.0.1:7500"
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%s: got %d, want %d", origin, rec.Code, want)
		}
	}
}

func TestUntrackedProjectIsReadOnly(t *testing.T) {
	for _, track := range []int{projects.TrackNew, projects.TrackIgnored} {
		s, p := newServer(t)
		if err := projects.SetTrack(s.DB, p.ID, track); err != nil {
			t.Fatal(err)
		}
		before, _ := os.ReadFile(filepath.Join(p.Path, "BACKLOG.md"))
		h := s.Handler()
		for path, body := range map[string]string{
			"/api/items":                       `{"project":"` + p.ID + `","title":"x"}`,
			"/api/items/" + p.ID + "/T-1/move": `{"status":"done","note":"Evidence: x"}`,
			"/api/decisions/" + p.ID + "/D-1":  `{"answer":"(a) SQLite"}`,
		} {
			rec := do(t, h, "POST", path, body)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "track it first") {
				t.Errorf("track %d %s: %d %s", track, path, rec.Code, rec.Body)
			}
		}
		if after, _ := os.ReadFile(filepath.Join(p.Path, "BACKLOG.md")); string(after) != string(before) {
			t.Errorf("track %d: BACKLOG.md written", track)
		}
	}
}

// addDiffDecision adds a decision with a Diff note and writes the diff file
// (when file is not "") under the data dir.
func addDiffDecision(t *testing.T, s *Server, p projects.Project, note, file, diff string) string {
	t.Helper()
	if file != "" {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(diff), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	it, err := actions.Add(actions.Deps{DB: s.DB}, p, backlog.Item{Kind: backlog.KindDecision, Status: backlog.NeedsDecision,
		Title: "Apply proposal", Notes: []backlog.Note{{Key: "Options", Text: "(a) apply (b) reject"}, {Key: backlog.KeyDiff, Text: note}}})
	if err != nil {
		t.Fatal(err)
	}
	return it.ID
}

func needsYouDecision(t *testing.T, s *Server, id string) decisionJSON {
	t.Helper()
	rec := do(t, s.Handler(), "GET", "/api/needs-you", "")
	var v struct {
		Decisions []decisionJSON `json:"decisions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	for _, d := range v.Decisions {
		if d.ID == id {
			return d
		}
	}
	t.Fatalf("no decision %s in %s", id, rec.Body)
	return decisionJSON{}
}

func TestDecisionDiffUsesRetroResolver(t *testing.T) {
	const diff = "--- a/kit/x.md\n+++ b/kit/x.md\n@@ -1 +1 @@\n-a\n+b\n"
	s, p := newServer(t)
	secret := filepath.Join(s.Cfg.DataDir, "secret.diff")
	tests := []struct {
		name, note, file string
		wantDiff         bool
	}{
		{"data dir proposal", "proposals/D-9.diff", filepath.Join(s.Cfg.DataDir, "proposals", "D-9.diff"), true},
		{"kit proposal", "kit/proposals/D-8.diff", filepath.Join(s.Cfg.BatonRepo, "kit", "proposals", "D-8.diff"), true},
		{"absolute", secret, secret, false},
		{"outside proposals", "secret.diff", secret, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id := addDiffDecision(t, s, p, tc.note, tc.file, diff)
			d := needsYouDecision(t, s, id)
			if got := d.Diff != "" && d.DiffSHA256 == retro.HashDiff([]byte(diff)); got != tc.wantDiff {
				t.Fatalf("diff %q sha %q, want shown=%v", d.Diff, d.DiffSHA256, tc.wantDiff)
			}
			if !tc.wantDiff && (d.Diff != "" || d.DiffSHA256 != "") {
				t.Fatalf("refused diff served: %+v", d)
			}
		})
	}
}

func TestDecideRunsBeforeHookWithShownHash(t *testing.T) {
	tests := []struct {
		name     string
		hookErr  error
		wantCode int
		wantOpen bool
	}{
		{"apply ok", nil, 200, false},
		{"apply fails", errors.New("hunks do not apply"), http.StatusUnprocessableEntity, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, p := newServer(t)
			var gotSHA string
			s.BeforeDecide = func(sha string) func(projects.Project, backlog.Item, string) error {
				return func(projects.Project, backlog.Item, string) error { gotSHA = sha; return tc.hookErr }
			}
			rec := do(t, s.Handler(), "POST", "/api/decisions/"+p.ID+"/D-1", `{"answer":"(a) SQLite","diff_sha256":"abc123"}`)
			if rec.Code != tc.wantCode {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if gotSHA != "abc123" {
				t.Errorf("hook got sha %q", gotSHA)
			}
			if tc.hookErr != nil && !strings.Contains(rec.Body.String(), "hunks do not apply") {
				t.Errorf("error body %s", rec.Body)
			}
			doc, _ := backlog.OpenStore(p.Path).Load()
			if open := doc.Find("D-1").Status == backlog.NeedsDecision; open != tc.wantOpen {
				t.Errorf("open = %v", open)
			}
		})
	}
}

// TestBacklogReportsDependencies: the board API carries the tasks an item
// names (depends_on) and those not Done yet (waiting_for).
func TestBacklogReportsDependencies(t *testing.T) {
	s, p := newServer(t) // T-1 "Write tests" is In progress
	d := actions.Deps{DB: s.DB}
	if _, err := actions.Add(d, p, backlog.Item{Title: "Ship it", Status: backlog.Ready, Owner: "agent",
		Body: []string{"After T-1 and T-9."}}); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	rec := do(t, h, "GET", "/api/backlog?project="+p.ID, "")
	var v struct {
		Items []struct {
			ID         string   `json:"id"`
			DependsOn  []string `json:"depends_on"`
			WaitingFor []string `json:"waiting_for"`
			Cycle      bool     `json:"waiting_cycle"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, it := range v.Items {
		switch it.ID {
		case "T-2":
			seen++
			if !slices.Equal(it.DependsOn, []string{"T-1", "T-9"}) || !slices.Equal(it.WaitingFor, []string{"T-1"}) {
				t.Errorf("T-2 = %+v", it)
			}
		case "T-1":
			seen++
			if it.DependsOn == nil || it.WaitingFor == nil || len(it.DependsOn)+len(it.WaitingFor) != 0 {
				t.Errorf("T-1 = %+v", it) // empty arrays, never null
			}
		}
	}
	if seen != 2 {
		t.Fatalf("items: %s", rec.Body)
	}
	// two items waiting for each other are flagged
	for _, b := range []string{"After T-4.", "After T-3."} {
		if _, err := actions.Add(d, p, backlog.Item{Title: "Loop", Status: backlog.Ready, Body: []string{b}}); err != nil {
			t.Fatal(err)
		}
	}
	rec = do(t, h, "GET", "/api/backlog?project="+p.ID, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	for _, it := range v.Items {
		if want := it.ID == "T-3" || it.ID == "T-4"; it.Cycle != want {
			t.Errorf("%s waiting_cycle = %v, want %v", it.ID, it.Cycle, want)
		}
	}
	rec = do(t, h, "POST", "/api/items/"+p.ID+"/T-1/move", `{"status":"done","note":"Evidence: ok"}`)
	if rec.Code != 200 {
		t.Fatalf("move: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, h, "POST", "/api/items/"+p.ID+"/T-2/move", `{"status":"ready"}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"waiting_for":[]`) {
		t.Fatalf("T-1 is Done, nothing to wait for: %d %s", rec.Code, rec.Body)
	}
}

// A learned lesson is approved only with the hash of the diff that was shown.
func TestLessonDecisionNeedsTheShownHash(t *testing.T) {
	s, _ := newServer(t)
	dir := s.Cfg.BatonRepo
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "BACKLOG.md"), []byte("# Backlog\n\n## Needs decision\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rd := retro.Deps{DB: s.DB, Cfg: s.Cfg, Vault: s.Vault}
	p := retro.BatonProject(rd)
	p.ID, p.Name, p.Profile, p.Track = projects.ID(dir), "baton", "private", projects.TrackTracked
	if _, err := projects.Sync(s.DB, []projects.Project{p}); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetTrack(s.DB, p.ID, projects.TrackTracked); err != nil {
		t.Fatal(err)
	}
	s.BeforeDecide = func(sha string) func(projects.Project, backlog.Item, string) error { return retro.DecideHook(rd, sha) }
	a, err := retro.FileLessons(rd, "r-1", "alpha T-1", []string{"Close the rows first."})
	if err != nil {
		t.Fatal(err)
	}
	url := "/api/decisions/" + p.ID + "/" + a.ID
	if rec := do(t, s.Handler(), "POST", url, `{"answer":"(a) apply"}`); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("without the hash: %d %s", rec.Code, rec.Body)
	}
	d := needsYouDecision(t, s, a.ID)
	if rec := do(t, s.Handler(), "POST", url, `{"answer":"(a) apply","diff_sha256":"`+d.DiffSHA256+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("with the shown hash: %d %s", rec.Code, rec.Body)
	}
}
