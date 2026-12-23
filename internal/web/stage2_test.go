package web

import (
	"baton/internal/restrict"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/agents"
	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/gitident"
	"baton/internal/gitsync"
	"baton/internal/projects"
	"baton/internal/review"
	"baton/internal/settings"
)

// Key sets of the stage-2 JSON objects, exactly as web/src/api.ts declares them.
const (
	keysAgentSession   = "item_id last_action last_seen model origin project project_id session state state_since tool usd"
	keysRun            = "base_branch branch cap_usd ended id item_id model profile project project_id reason route size started state summary tool usd"
	keysQueuedItem     = "item_id model project project_id size title tool"
	keysDispatchStatus = "breaker budget_error draining egress budget_usd codex_limit codex_runs enabled month_budget_usd month_spent_usd paused plan_waits queue reason reserved_usd running spent_usd"
	keysReviewDetail   = "diff files gates run truncated"
	keysFileStat       = "added deleted path"
	keysSystem         = "dispatch hooks ingest owner_handle scan serve vault_name weekly work_profile"
	keysBrain          = "coverage feed health usage"
	keysVaultHealth    = "conflicts folders inbox notes today_log"
	keysCoverage       = "last_commit name note note_updated profile project_id reads_7d stale suggestions writes_7d"
	keysUsage          = "code_sessions_no_write sessions top_notes with_context with_write"
	keysNoteCount      = "note reads"
	keysBrainEvent     = "obsidian_url op origin project project_id session target tool ts"
	keysWaiting        = "last_action project project_id session state state_since tool"
	keysReviewReady    = "item_id project project_id summary title usd"
	keysProjectAgent   = "model state tool"
	keysCenter         = "approvals decisions_waiting done_today live_sessions waiting_for_you"
	keysNeedsYou       = "decisions new_projects proposals reviews waiting"
)

func wantKeys(t *testing.T, what string, v any, want string) {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s: not an object: %#v", what, v)
	}
	got := make([]string, 0, len(m))
	for k := range m {
		got = append(got, k)
	}
	sort.Strings(got)
	w := strings.Fields(want)
	sort.Strings(w)
	if !slices.Equal(got, w) {
		t.Fatalf("%s keys = %v, want %v", what, got, w)
	}
}

func getJSON(t *testing.T, h http.Handler, path string) map[string]any {
	t.Helper()
	rec := do(t, h, "GET", path, "")
	if rec.Code != 200 {
		t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("GET %s: %v %s", path, err, rec.Body)
	}
	return m
}

func list(t *testing.T, v any) []any {
	t.Helper()
	l, ok := v.([]any)
	if !ok {
		t.Fatalf("not an array: %#v", v)
	}
	return l
}

func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }

func rfcOf(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func apply(t *testing.T, s *Server, ev agents.HookEvent) {
	t.Helper()
	if err := agents.Apply(s.DB, ev, agents.ResolverFor(s.DB)); err != nil {
		t.Fatal(err)
	}
}

// fixedNow pins the server clock (second precision, like the JSON).
func fixedNow(s *Server, now time.Time) time.Time {
	now = now.Truncate(time.Second)
	s.Now = func() time.Time { return now }
	return now
}

func TestAgentsEndpoint(t *testing.T) {
	s, p := newServer(t)
	now := fixedNow(s, time.Now())
	apply(t, s, agents.HookEvent{TS: now.Add(-time.Minute), Event: "PreToolUse", Session: "s-work", Cwd: p.Path, ToolName: "Edit", Action: "Edit server.go", Model: "claude-opus-5-5"})
	apply(t, s, agents.HookEvent{TS: now.Add(-2 * time.Minute), Event: "PermissionRequest", Session: "s-appr", Cwd: p.Path, ToolName: "Bash", Action: "Bash rm"})
	apply(t, s, agents.HookEvent{TS: now.Add(-5 * time.Minute), Event: "Stop", Session: "s-wait", Cwd: "/elsewhere"})
	apply(t, s, agents.HookEvent{TS: now.Add(-40 * time.Minute), Event: "Stop", Session: "s-idle", Cwd: p.Path})

	m := getJSON(t, s.Handler(), "/api/agents")
	wantKeys(t, "agents response", m, "sessions")
	ss := list(t, m["sessions"])
	var order []string
	for _, v := range ss {
		wantKeys(t, "AgentSession", v, keysAgentSession)
		order = append(order, obj(v)["session"].(string)+"="+obj(v)["state"].(string))
	}
	want := []string{"s-appr=approval", "s-wait=waiting", "s-work=working", "s-idle=idle"}
	if !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	work := obj(ss[2])
	if work["project_id"] != p.ID || work["project"] != "alpha" || work["last_action"] != "Edit server.go" ||
		work["model"] != "claude-opus-5-5" || work["origin"] != "owner" || work["tool"] != "claude" || work["item_id"] != "" {
		t.Fatalf("working session = %v", work)
	}
	if work["state_since"] != rfcOf(now.Add(-time.Minute)) || work["last_seen"] != rfcOf(now.Add(-time.Minute)) {
		t.Fatalf("times = %v / %v", work["state_since"], work["last_seen"])
	}
	if wait := obj(ss[1]); wait["project_id"] != "" || wait["project"] != "" {
		t.Fatalf("unresolved cwd must give empty project: %v", wait)
	}
	if idle := obj(ss[3]); idle["state_since"] != rfcOf(now.Add(-40*time.Minute+agents.IdleAfter)) {
		t.Fatalf("idle since = %v", idle["state_since"])
	}
}

func TestSystemEndpoint(t *testing.T) {
	s, _ := newServer(t)
	// Friday 2026-12-18 14:00 local: the next weekly review is Sunday 21:00.
	now := fixedNow(s, time.Date(2026, 12, 18, 14, 0, 0, 0, time.Local))
	s.Started, s.Version = now.Add(-time.Hour), "1.2.3"
	s.Runtime = &Runtime{}
	s.Runtime.Scanned(now.Add(-5 * time.Minute))
	s.Runtime.Ingested(now.Add(-time.Minute), nil)
	dir := t.TempDir()
	s.ClaudeSettings = filepath.Join(dir, "settings.json")

	// Nothing installed, no spool, weekly review never ran.
	m := getJSON(t, s.Handler(), "/api/system")
	wantKeys(t, "SystemStatus", m, keysSystem)
	wantKeys(t, "serve", m["serve"], "started version")
	wantKeys(t, "scan", m["scan"], "last")
	wantKeys(t, "ingest", m["ingest"], "last ok")
	wantKeys(t, "hooks", m["hooks"], "installed last_event")
	wantKeys(t, "weekly", m["weekly"], "last last_ok next")
	wantKeys(t, "dispatch", m["dispatch"], "enabled notify paused reason")
	if h := obj(m["hooks"]); h["installed"] != false || h["last_event"] != nil {
		t.Fatalf("hooks = %v", h)
	}
	if w := obj(m["weekly"]); w["last"] != nil || w["last_ok"] != nil || w["next"] != rfcOf(time.Date(2026, 12, 20, 21, 0, 0, 0, time.Local)) {
		t.Fatalf("weekly = %v", w)
	}
	if sv := obj(m["serve"]); sv["started"] != rfcOf(now.Add(-time.Hour)) || sv["version"] != "1.2.3" {
		t.Fatalf("serve = %v", sv)
	}
	if sc := obj(m["scan"]); sc["last"] != rfcOf(now.Add(-5*time.Minute)) {
		t.Fatalf("scan = %v", sc)
	}
	if in := obj(m["ingest"]); in["last"] != rfcOf(now.Add(-time.Minute)) || in["ok"] != true {
		t.Fatalf("ingest = %v", in)
	}
	if d := obj(m["dispatch"]); d["enabled"] != true || d["paused"] != false || d["reason"] != "" || d["notify"] != true {
		t.Fatalf("dispatch = %v", d)
	}

	// Hooks installed, a hook fired 30 s ago, the weekly log reports an error.
	if _, err := agents.InstallClaudeHooks(s.ClaudeSettings, "/opt/baton/baton", filepath.Join(dir, "backups")); err != nil {
		t.Fatal(err)
	}
	if err := agents.AppendHook(s.Cfg.DataDir, "Stop", []byte(`{"session_id":"x","cwd":"/tmp"}`)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(agents.SpoolPath(s.Cfg.DataDir), now.Add(-30*time.Second), now.Add(-30*time.Second)); err != nil {
		t.Fatal(err)
	}
	weekly := filepath.Join(s.Cfg.DataDir, "weekly.log")
	if err := os.WriteFile(weekly, []byte("retro start\nERROR: claude exited 1\nretro end\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(weekly, now.Add(-48*time.Hour), now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	s.Runtime.Ingested(now, os.ErrPermission)
	m = getJSON(t, s.Handler(), "/api/system")
	if h := obj(m["hooks"]); h["installed"] != true || h["last_event"] != rfcOf(now.Add(-30*time.Second)) {
		t.Fatalf("hooks = %v", h)
	}
	if w := obj(m["weekly"]); w["last"] != rfcOf(now.Add(-48*time.Hour)) || w["last_ok"] != false {
		t.Fatalf("weekly = %v", w)
	}
	if in := obj(m["ingest"]); in["ok"] != false {
		t.Fatalf("ingest = %v", in)
	}
	if err := os.WriteFile(weekly, []byte("retro start\nall good\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if w := obj(getJSON(t, s.Handler(), "/api/system")["weekly"]); w["last_ok"] != true {
		t.Fatalf("weekly = %v", w)
	}
}

func TestNextWeekly(t *testing.T) {
	loc := time.Local
	tests := []struct {
		now       time.Time
		day, at   string
		want      time.Time
		wantValid bool
	}{
		{time.Date(2026, 12, 18, 14, 0, 0, 0, loc), "Sunday", "21:00", time.Date(2026, 12, 20, 21, 0, 0, 0, loc), true},
		{time.Date(2026, 12, 20, 20, 59, 0, 0, loc), "sunday", "21:00", time.Date(2026, 12, 20, 21, 0, 0, 0, loc), true},
		{time.Date(2026, 12, 20, 21, 0, 0, 0, loc), "Sunday", "21:00", time.Date(2026, 12, 27, 21, 0, 0, 0, loc), true},
		{time.Date(2026, 12, 18, 14, 0, 0, 0, loc), "Mon", "07:30", time.Date(2026, 12, 21, 7, 30, 0, 0, loc), true},
		{time.Date(2026, 12, 18, 14, 0, 0, 0, loc), "", "", time.Date(2026, 12, 20, 21, 0, 0, 0, loc), true},
		{time.Date(2026, 12, 18, 14, 0, 0, 0, loc), "Someday", "21:00", time.Time{}, false},
		{time.Date(2026, 12, 18, 14, 0, 0, 0, loc), "Sunday", "25:00", time.Time{}, false},
	}
	for _, tc := range tests {
		got, ok := nextWeekly(tc.now, tc.day, tc.at)
		if ok != tc.wantValid || !got.Equal(tc.want) {
			t.Errorf("nextWeekly(%v, %q, %q) = %v %v, want %v %v", tc.now, tc.day, tc.at, got, ok, tc.want, tc.wantValid)
		}
	}
}

// gitProject adds a tracked git project "beta" whose backlog has one
// @agent item, T-1.
func gitProject(t *testing.T, s *Server) projects.Project {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "beta")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	md := "# Backlog\n\n## Needs decision\n\n## Ready\n\n- [ ] T-1 Add the thing @agent size:s\n\n## In progress\n\n## In review\n\n## Blocked\n\n## Done\n"
	if err := os.WriteFile(filepath.Join(dir, "BACKLOG.md"), []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# beta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"commit", "-q", "-m", "init"}} {
		runGit(t, dir, args...)
	}
	p := projects.Project{ID: projects.ID(dir), Path: dir, Name: "beta", Profile: "private", Git: true}
	if _, err := projects.Sync(s.DB, []projects.Project{p}); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetTrack(s.DB, p.ID, projects.TrackTracked); err != nil {
		t.Fatal(err)
	}
	p.Track = projects.TrackTracked
	return p
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commitRunner is a fake agent: it commits one file in the worktree.
type commitRunner struct {
	t     *testing.T
	mu    sync.Mutex
	specs []dispatch.RunSpec
	// extra are more files (path -> content) the agent commits with thing.go.
	extra map[string]string
}

func (r *commitRunner) Run(_ context.Context, s dispatch.RunSpec) dispatch.RunResult {
	r.mu.Lock()
	r.specs = append(r.specs, s)
	r.mu.Unlock()
	if s.OnStart != nil {
		s.OnStart(os.Getpid())
	}
	if err := os.WriteFile(filepath.Join(s.Worktree, "thing.go"), []byte("package thing\n"), 0o644); err != nil {
		return dispatch.RunResult{Err: err}
	}
	r.mu.Lock()
	extra := r.extra
	r.mu.Unlock()
	for name, body := range extra {
		if err := os.WriteFile(filepath.Join(s.Worktree, name), []byte(body), 0o644); err != nil {
			return dispatch.RunResult{Err: err}
		}
	}
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", "add the thing"}} {
		cmd := exec.Command("git", append([]string{"-C", s.Worktree}, args...)...)
		cmd.Env = s.Env
		if out, err := cmd.CombinedOutput(); err != nil {
			r.t.Errorf("fake agent git %v: %v %s", args, err, out)
			return dispatch.RunResult{Err: err}
		}
	}
	return dispatch.RunResult{USD: 1.25, Summary: "Added the thing.\nVerified with go test."}
}

func withDispatcher(t *testing.T, s *Server) (*dispatch.Dispatcher, *commitRunner) {
	t.Helper()
	r := &commitRunner{t: t}
	d := &dispatch.Dispatcher{DB: s.DB, Cfg: s.Cfg, Vault: s.Vault, Now: s.Now,
		Runner: func(string) dispatch.Runner { return r },
		Check:  func(context.Context, string) (bool, string) { return true, "ok   go test" }}
	s.Dispatcher = d
	s.RunCtx = context.Background()
	t.Cleanup(d.Wait)
	return d, r
}

func itemStatus(t *testing.T, p projects.Project, id string) backlog.Status {
	t.Helper()
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		t.Fatal(err)
	}
	it := doc.Find(id)
	if it == nil {
		t.Fatalf("no item %s", id)
	}
	return it.Status
}

func TestDispatchEndpointsPauseResume(t *testing.T) {
	s, alpha := newServer(t)
	now := fixedNow(s, time.Now())
	beta := gitProject(t, s)
	h := s.Handler()
	if _, err := s.DB.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, usd, cap_usd, pid)
		VALUES ('r-live', ?, 'T-9', 'claude', 'claude-sonnet-5-5', 's', 'baton/T-9-x', 'main', '/nonexistent', 'running', ?, 0.5, 3, ?)`,
		alpha.ID, now.Add(-time.Minute).Unix(), os.Getpid()); err != nil {
		t.Fatal(err)
	}

	m := getJSON(t, h, "/api/dispatch")
	wantKeys(t, "DispatchStatus", m, keysDispatchStatus)
	if m["enabled"] != true || m["paused"] != false || m["reason"] != "" || m["budget_usd"] != 50.0 || m["codex_limit"] != 6.0 {
		t.Fatalf("status = %v", m)
	}
	running := list(t, m["running"])
	if len(running) != 1 {
		t.Fatalf("running = %v", running)
	}
	wantKeys(t, "Run", running[0], keysRun)
	r := obj(running[0])
	if r["id"] != "r-live" || r["project"] != "alpha" || r["ended"] != nil || r["started"] != rfcOf(now.Add(-time.Minute)) ||
		r["state"] != "running" || r["summary"] != "" || r["reason"] != "" || r["cap_usd"] != 3.0 {
		t.Fatalf("run = %v", r)
	}
	queue := list(t, m["queue"])
	if len(queue) != 1 {
		t.Fatalf("queue = %v", queue)
	}
	wantKeys(t, "QueuedItem", queue[0], keysQueuedItem)
	if q := obj(queue[0]); q["project_id"] != beta.ID || q["item_id"] != "T-1" || q["size"] != "s" || q["tool"] != "claude" || q["title"] != "Add the thing" {
		t.Fatalf("queue[0] = %v", q)
	}

	// A cross-origin write is refused and changes nothing.
	req := do(t, guardOrigin(h, "http://evil.example"), "POST", "/api/dispatch/pause", "{}")
	if req.Code != http.StatusForbidden || settings.Bool(s.DB, settings.KeyDispatchPaused, false) {
		t.Fatalf("cross-origin pause: %d", req.Code)
	}

	rec := do(t, h, "POST", "/api/dispatch/pause", "{}")
	if rec.Code != 200 {
		t.Fatalf("pause: %d %s", rec.Code, rec.Body)
	}
	var ok map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &ok)
	wantKeys(t, "OkResponse", ok, "ok")
	m = getJSON(t, h, "/api/dispatch")
	if m["paused"] != true || m["reason"] != "paused" {
		t.Fatalf("after pause: %v", m)
	}
	if d := obj(getJSON(t, h, "/api/system")["dispatch"]); d["paused"] != true || d["reason"] != "paused" {
		t.Fatalf("system after pause: %v", d)
	}
	if rec := do(t, h, "POST", "/api/dispatch/resume", "{}"); rec.Code != 200 {
		t.Fatalf("resume: %d %s", rec.Code, rec.Body)
	}
	if m = getJSON(t, h, "/api/dispatch"); m["paused"] != false || m["reason"] != "" {
		t.Fatalf("after resume: %v", m)
	}
	if rec := do(t, h, "POST", "/api/dispatch/stop", "{}"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown dispatch action: %d", rec.Code)
	}
}

// guardOrigin sets an Origin header on every request.
func guardOrigin(h http.Handler, origin string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Origin", origin)
		h.ServeHTTP(w, r)
	})
}

// TestDispatchStatusShowsPool: /api/dispatch spends the shared pool (the
// other side's spend through Dispatcher.External).
func TestDispatchStatusShowsPool(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	d, _ := withDispatcher(t, s)
	d.External = func(string) (float64, int) { return 12.5, 3 }
	m := getJSON(t, s.Handler(), "/api/dispatch")
	if m["spent_usd"] != 12.5 || m["codex_runs"] != 3.0 {
		t.Fatalf("status = %v, want the pool's 12.5 USD and 3 codex runs", m)
	}
}

func TestReviewEndpointsDirtyTree409(t *testing.T) {
	s, alpha := newServer(t)
	fixedNow(s, time.Now())
	beta := gitProject(t, s)
	d, _ := withDispatcher(t, s)
	h := s.Handler()

	// Without a dispatcher-ready item: untracked or unknown projects are refused.
	if rec := do(t, h, "POST", "/api/runs/"+alpha.ID+"/T-404", "{}"); rec.Code == 200 {
		t.Fatalf("run of a missing item: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "POST", "/api/runs/nope/T-1", "{}"); rec.Code != http.StatusNotFound {
		t.Fatalf("run in unknown project: %d %s", rec.Code, rec.Body)
	}

	rec := do(t, h, "POST", "/api/runs/"+beta.ID+"/T-1", "{}")
	if rec.Code != 200 {
		t.Fatalf("run now: %d %s", rec.Code, rec.Body)
	}
	var started map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	wantKeys(t, "RunResponse", started, "run")
	wantKeys(t, "Run", started["run"], keysRun)
	if r := obj(started["run"]); r["state"] != "running" || r["ended"] != nil || r["branch"] != "baton/T-1-add-the-thing" || r["project"] != "beta" {
		t.Fatalf("started run = %v", r)
	}
	d.Wait()

	m := getJSON(t, h, "/api/reviews/"+beta.ID+"/T-1")
	wantKeys(t, "ReviewDetail", m, keysReviewDetail)
	wantKeys(t, "Run", m["run"], keysRun)
	run := obj(m["run"])
	if run["state"] != "review" || run["ended"] == nil || run["usd"] != 1.25 || !strings.HasPrefix(run["summary"].(string), "Added the thing.") {
		t.Fatalf("review run = %v", run)
	}
	files := list(t, m["files"])
	if len(files) != 1 {
		t.Fatalf("files = %v", files)
	}
	wantKeys(t, "FileStat", files[0], keysFileStat)
	if f := obj(files[0]); f["path"] != "thing.go" || f["added"] != 1.0 || f["deleted"] != 0.0 {
		t.Fatalf("file = %v", f)
	}
	if !strings.Contains(m["diff"].(string), "+package thing") || m["truncated"] != false || m["gates"] != "ok   go test" {
		t.Fatalf("diff/gates = %q %v %q", m["diff"], m["truncated"], m["gates"])
	}
	if rec := do(t, h, "GET", "/api/reviews/"+beta.ID+"/T-404", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("review of an item without run: %d", rec.Code)
	}

	// The owner has uncommitted work: Merge refuses with 409 naming the file.
	if err := os.WriteFile(filepath.Join(beta.Path, "x.go"), []byte("package x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = do(t, h, "POST", "/api/reviews/"+beta.ID+"/T-1/merge", "{}")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "x.go") {
		t.Fatalf("dirty merge: %d %s", rec.Code, rec.Body)
	}
	var e map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &e)
	wantKeys(t, "error", e, "error")
	if itemStatus(t, beta, "T-1") != backlog.InReview {
		t.Fatal("refused merge changed the item")
	}

	// Send back needs feedback.
	if rec := do(t, h, "POST", "/api/reviews/"+beta.ID+"/T-1/send-back", `{"feedback":"  "}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty feedback: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "POST", "/api/reviews/"+beta.ID+"/T-1/rebase", "{}"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown review action: %d", rec.Code)
	}

	if err := os.Remove(filepath.Join(beta.Path, "x.go")); err != nil {
		t.Fatal(err)
	}
	rec = do(t, h, "POST", "/api/reviews/"+beta.ID+"/T-1/merge", "{}")
	if rec.Code != 200 {
		t.Fatalf("merge: %d %s", rec.Code, rec.Body)
	}
	if itemStatus(t, beta, "T-1") != backlog.Done {
		t.Fatal("merge did not move the item to Done")
	}
	if log := runGit(t, beta.Path, "log", "-1", "--format=%s"); !strings.HasPrefix(log, "Merge T-1") {
		t.Fatalf("merge commit = %q", log)
	}
	// Merging again: the item is no longer in review.
	if rec := do(t, h, "POST", "/api/reviews/"+beta.ID+"/T-1/merge", "{}"); rec.Code != http.StatusConflict {
		t.Fatalf("second merge: %d %s", rec.Code, rec.Body)
	}
}

func TestReviewErrorCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{"dirty", fmt.Errorf("%w: x.go", review.ErrDirtyTree), http.StatusConflict},
		{"wrong branch", review.ErrWrongBranch, http.StatusConflict},
		{"not in review", review.ErrNotInReview, http.StatusConflict},
		{"conflict", review.ErrMergeConflict, http.StatusConflict},
		{"merge failed", fmt.Errorf("%w: boom", review.ErrMergeFailed), http.StatusConflict},
		{"commit failed", review.ErrCommitFailed, http.StatusConflict},
		{"no git identity", fmt.Errorf("review: %w", gitident.ErrNoIdentity), http.StatusConflict},
		{"no run", dispatch.ErrNoRun, http.StatusNotFound},
		{"unknown project", projects.ErrNotFound, http.StatusNotFound},
		{"untracked", errUntracked, http.StatusForbidden},
		{"main moved on forgejo", review.ErrMainMoved, http.StatusConflict},
		{"sync paused", fmt.Errorf("sync: %w", gitsync.ErrPaused), http.StatusConflict},
		{"other", errors.New("boom"), http.StatusInternalServerError},
	} {
		if got := reviewCode(tc.err); got != tc.code {
			t.Errorf("%s: code %d, want %d", tc.name, got, tc.code)
		}
	}
}

// TestReviewMergeUsesServerSyncAndPush: in the server role Merge syncs
// main first (a paused sync is a 409 that changes nothing) and pushes main
// after the merge commit.
func TestReviewMergeUsesServerSyncAndPush(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	beta := gitProject(t, s)
	d, _ := withDispatcher(t, s)
	h := s.Handler()
	if rec := do(t, h, "POST", "/api/runs/"+beta.ID+"/T-1", "{}"); rec.Code != 200 {
		t.Fatalf("run now: %d %s", rec.Code, rec.Body)
	}
	d.Wait()

	syncs := 0
	s.ReviewSync = func(context.Context, projects.Project) error {
		syncs++
		return fmt.Errorf("beta: %w", gitsync.ErrPaused)
	}
	var pushed []string
	s.ReviewPush = func(_ context.Context, p projects.Project, branch string) error {
		pushed = append(pushed, p.Name+" "+branch)
		return nil
	}
	if rec := do(t, h, "POST", "/api/reviews/"+beta.ID+"/T-1/merge", "{}"); rec.Code != http.StatusConflict {
		t.Fatalf("merge with paused sync: %d %s", rec.Code, rec.Body)
	}
	if syncs != 1 || len(pushed) != 0 || itemStatus(t, beta, "T-1") != backlog.InReview {
		t.Fatalf("paused sync: syncs=%d pushed=%v status=%v", syncs, pushed, itemStatus(t, beta, "T-1"))
	}
	s.ReviewSync = func(context.Context, projects.Project) error { syncs++; return nil }
	if rec := do(t, h, "POST", "/api/reviews/"+beta.ID+"/T-1/merge", "{}"); rec.Code != 200 {
		t.Fatalf("merge: %d %s", rec.Code, rec.Body)
	}
	if syncs != 2 || len(pushed) != 1 || pushed[0] != "beta main" {
		t.Fatalf("merge: syncs=%d pushed=%v", syncs, pushed)
	}
}

func TestBrainEndpoint(t *testing.T) {
	s, p := newServer(t)
	now := fixedNow(s, time.Now())
	if err := os.WriteFile(filepath.Join(s.Vault.Root, "02_Projects", "My Note.md"), []byte("# My Note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, e := range []agents.BrainEvent{
		{TS: now.Add(-30 * 24 * time.Hour), Tool: "claude", Session: "s0", ProjectID: p.ID, Op: "read", Target: "02_Projects/Old.md"},
		{TS: now.Add(-2 * time.Minute), Tool: "claude", Session: "s1", ProjectID: p.ID, Op: "search", Target: "archive"},
		{TS: now.Add(-time.Minute), Tool: "claude", Session: "s1", ProjectID: p.ID, Op: "read", Target: "02_Projects/My Note.md"},
		{TS: now.Add(-10 * time.Second), ProjectID: p.ID, Op: "write", Target: "02_Projects/Alpha.md", Origin: "baton"},
	} {
		if err := agents.RecordBrainEvent(s.DB, e); err != nil {
			t.Fatal(err)
		}
	}

	m := getJSON(t, s.Handler(), "/api/brain")
	wantKeys(t, "BrainResponse", m, keysBrain)
	wantKeys(t, "VaultHealth", m["health"], keysVaultHealth)
	health := obj(m["health"])
	if health["notes"].(float64) < 2 || obj(health["folders"])["02_Projects"].(float64) < 2 || len(list(t, health["conflicts"])) != 0 {
		t.Fatalf("health = %v", health)
	}

	cov := list(t, m["coverage"])
	if len(cov) != 1 {
		t.Fatalf("coverage = %v", cov)
	}
	wantKeys(t, "ProjectCoverage", cov[0], keysCoverage)
	c := obj(cov[0])
	if c["project_id"] != p.ID || c["note"] != "02_Projects/Alpha.md" || c["note_updated"] == nil || c["last_commit"] != nil ||
		c["writes_7d"] != 1.0 || c["profile"] != "yonder" || len(list(t, c["suggestions"])) != 0 {
		t.Fatalf("coverage[0] = %v", c)
	}

	wantKeys(t, "BrainUsage", m["usage"], keysUsage)
	top := list(t, obj(m["usage"])["top_notes"])
	if len(top) != 1 {
		t.Fatalf("top notes (the 30-day-old read must not count) = %v", top)
	}
	wantKeys(t, "top_notes[0]", top[0], keysNoteCount)
	if n := obj(top[0]); n["note"] != "02_Projects/My Note.md" || n["reads"] != 1.0 {
		t.Fatalf("top note = %v", n)
	}

	feed := list(t, m["feed"])
	if len(feed) != 4 {
		t.Fatalf("feed = %v", feed)
	}
	for _, f := range feed {
		wantKeys(t, "BrainEvent", f, keysBrainEvent)
	}
	baton, read, search := obj(feed[0]), obj(feed[1]), obj(feed[2])
	if baton["tool"] != "baton" || baton["origin"] != "baton" || baton["session"] != "" || baton["op"] != "write" ||
		baton["ts"] != rfcOf(now.Add(-10*time.Second)) || baton["project"] != "alpha" {
		t.Fatalf("baton event = %v", baton)
	}
	if read["obsidian_url"] != "obsidian://open?vault=Brain&file=02_Projects%2FMy%20Note" || read["ts"] != rfcOf(now.Add(-time.Minute)) ||
		read["tool"] != "claude" || read["origin"] != "session" {
		t.Fatalf("read event = %v", read)
	}
	if search["obsidian_url"] != "" || search["target"] != "archive" {
		t.Fatalf("search event = %v", search)
	}
}

func TestNeedsYouIncludesWaitingAndReviews(t *testing.T) {
	s, p := newServer(t)
	now := fixedNow(s, time.Now())
	wt := filepath.Join(t.TempDir(), "worktree")
	if _, err := s.DB.Exec(`INSERT INTO worktrees (path, project_id, item_id, run_id) VALUES (?, ?, 'T-2', 'r-1')`, wt, p.ID); err != nil {
		t.Fatal(err)
	}
	apply(t, s, agents.HookEvent{TS: now.Add(-5 * time.Minute), Event: "Stop", Session: "s-wait", Cwd: p.Path, Action: "Read a.go"})
	apply(t, s, agents.HookEvent{TS: now.Add(-20 * time.Minute), Event: "PermissionRequest", Session: "s-appr", Cwd: p.Path, ToolName: "Bash", Action: "Bash rm"})
	apply(t, s, agents.HookEvent{TS: now.Add(-40 * time.Minute), Event: "Stop", Session: "s-idle", Cwd: p.Path})
	apply(t, s, agents.HookEvent{TS: now.Add(-time.Minute), Event: "PreToolUse", Session: "s-work", Cwd: p.Path, ToolName: "Edit", Action: "Edit b.go"})
	apply(t, s, agents.HookEvent{TS: now.Add(-time.Minute), Event: "Stop", Session: "s-run", Cwd: wt})
	apply(t, s, agents.HookEvent{TS: now.Add(-3 * time.Hour), Event: "Stop", Session: "s-gone", Cwd: p.Path})

	d := actions.Deps{DB: s.DB}
	if _, err := actions.Add(d, p, backlog.Item{Title: "Reviewed thing", Status: backlog.InReview}); err != nil {
		t.Fatal(err)
	}
	if _, err := actions.Add(d, p, backlog.Item{Title: "Moved back by hand", Status: backlog.Ready}); err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct{ id, item string }{{"r-rev", "T-2"}, {"r-stale", "T-3"}} {
		if _, err := s.DB.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, ended, usd, cap_usd, summary)
			VALUES (?, ?, ?, 'claude', 'claude-sonnet-5-5', 's', 'baton/x', 'main', '/nonexistent', 'review', ?, ?, 1.5, 3, 'Did it.
More.')`, r.id, p.ID, r.item, now.Add(-time.Hour).Unix(), now.Add(-30*time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
	}

	m := getJSON(t, s.Handler(), "/api/needs-you")
	wantKeys(t, "NeedsYou", m, keysNeedsYou)
	waiting := list(t, m["waiting"])
	var got []string
	for _, w := range waiting {
		wantKeys(t, "WaitingSession", w, keysWaiting)
		got = append(got, obj(w)["session"].(string)+"="+obj(w)["state"].(string))
	}
	if want := []string{"s-appr=approval", "s-wait=waiting"}; !slices.Equal(got, want) {
		t.Fatalf("waiting = %v, want %v", got, want)
	}
	if w := obj(waiting[1]); w["project"] != "alpha" || w["last_action"] != "Read a.go" || w["state_since"] != rfcOf(now.Add(-5*time.Minute)) {
		t.Fatalf("waiting[1] = %v", w)
	}
	reviews := list(t, m["reviews"])
	if len(reviews) != 1 {
		t.Fatalf("reviews = %v", reviews)
	}
	wantKeys(t, "ReviewReady", reviews[0], keysReviewReady)
	if r := obj(reviews[0]); r["item_id"] != "T-2" || r["title"] != "Reviewed thing" || r["usd"] != 1.5 || r["summary"] != "Did it.\nMore." || r["project"] != "alpha" {
		t.Fatalf("review = %v", r)
	}

	ov := getJSON(t, s.Handler(), "/api/overview")
	wantKeys(t, "Center", ov["center"], keysCenter)
	if c := obj(ov["center"]); c["waiting_for_you"] != 1.0 || c["approvals"] != 1.0 {
		t.Fatalf("center = %v", c)
	}
	ps := list(t, ov["projects"])
	if len(ps) != 1 {
		t.Fatalf("projects = %v", ps)
	}
	if obj(ps[0])["status"] != "working" {
		t.Fatalf("a project with a working agent must be working: %v", obj(ps[0])["status"])
	}
	ags := list(t, obj(ps[0])["agents"])
	var states []string
	for _, a := range ags {
		wantKeys(t, "ProjectAgent", a, keysProjectAgent)
		states = append(states, obj(a)["state"].(string))
	}
	// Same order as /api/agents; the session ended 3 h ago is left out.
	if want := []string{"approval", "waiting", "waiting", "working", "idle"}; !slices.Equal(states, want) {
		t.Fatalf("agents = %v, want %v", states, want)
	}
	// Project detail keeps the stage-1 shape (no agents).
	det := getJSON(t, s.Handler(), "/api/projects/"+p.ID)
	if _, has := obj(det["project"])["agents"]; has {
		t.Fatal("project detail must not carry agents")
	}
}

func TestStage2ActivityKinds(t *testing.T) {
	for kind, want := range map[string]string{
		"agent_state": "agent_state", "brain": "brain", "run_started": "run_started",
		"run_review": "run_review", "run_failed": "run_failed", "merged": "merged",
	} {
		if got := uiKind(events.Event{Kind: kind}); got != want {
			t.Errorf("uiKind(%s) = %s, want %s", kind, got, want)
		}
	}
}

func TestLiveRecordsChangesOnce(t *testing.T) {
	s, p := newServer(t)
	now := time.Now().Truncate(time.Second)
	var notes []string
	l := &Live{DB: s.DB, Prices: s.Prices, Now: func() time.Time { return now }, Policy: restrict.New("work", true, nil),
		Notify: func(title, body string) { notes = append(notes, title+": "+body) }}
	apply(t, s, agents.HookEvent{TS: now.Add(-time.Minute), Event: "Stop", Session: "s-before-start", Cwd: p.Path})
	if err := agents.RecordBrainEvent(s.DB, agents.BrainEvent{TS: now.Add(-time.Minute), Tool: "claude", Session: "s0", Op: "read", Target: "old.md"}); err != nil {
		t.Fatal(err)
	}
	if err := l.Sync(); err != nil { // primes: nothing recorded for what happened before
		t.Fatal(err)
	}
	if n := countKind(t, s, "agent_state") + countKind(t, s, "brain"); n != 0 {
		t.Fatalf("priming recorded %d events", n)
	}

	apply(t, s, agents.HookEvent{TS: now, Event: "PermissionRequest", Session: "s-1234567890", Cwd: p.Path, ToolName: "Bash", Action: "Bash rm"})
	if err := agents.RecordBrainEvent(s.DB, agents.BrainEvent{TS: now, Tool: "claude", Session: "s-1234567890", ProjectID: p.ID, Op: "read", Target: "02_Projects/Alpha.md"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := l.Sync(); err != nil {
			t.Fatal(err)
		}
	}
	evs, _ := events.List(s.DB, time.Time{}, 0)
	var texts []string
	for _, e := range evs {
		if e.Kind == "agent_state" || e.Kind == "brain" {
			texts = append(texts, e.Kind+"|"+e.ProjectID+"|"+e.Text)
		}
	}
	sort.Strings(texts)
	want := []string{
		"agent_state|" + p.ID + "|claude s-123456 approval: Bash rm",
		"brain|" + p.ID + "|read 02_Projects/Alpha.md",
	}
	if !slices.Equal(texts, want) {
		t.Fatalf("events = %q, want %q", texts, want)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "alpha") || !strings.Contains(notes[0], "Bash rm") {
		t.Fatalf("notifications = %q", notes)
	}

	// Approval answered: working; a second change is recorded, no notification.
	apply(t, s, agents.HookEvent{TS: now.Add(time.Second), Event: "PostToolUse", Session: "s-1234567890", Cwd: p.Path, ToolName: "Bash"})
	if err := l.Sync(); err != nil {
		t.Fatal(err)
	}
	if n := countKind(t, s, "agent_state"); n != 2 || len(notes) != 1 {
		t.Fatalf("agent_state events = %d, notifications = %d", n, len(notes))
	}
}

func countKind(t *testing.T, s *Server, kind string) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(`SELECT count(*) FROM events WHERE kind = ?`, kind).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
