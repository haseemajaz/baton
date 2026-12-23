package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"baton/internal/config"
	"baton/internal/gitenv/gitenvtest"
	"baton/internal/projects"
	"baton/internal/state"
	"baton/internal/usage"
)

func TestMain(m *testing.M) {
	gitenvtest.DropInjectedConfig()
	// Keep the developer's global git config (hooksPath, signing) out of the temp repos.
	_ = os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	_ = os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.Exit(m.Run())
}

// insecureLine is split so this file does not trip the TLS gate itself.
const insecureLine = "var c = tls.Config{Insecure" + "SkipVerify: true}\n"

type fixture struct {
	home string
	db   *state.DB
	cfg  config.Config
}

// newFixture makes a temp HOME with git repos alpha, beta (~/work) and
// gamma (~/personal), registered in a fresh state DB; alpha is tracked.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, d := range []string{"work/alpha", "work/beta", "personal/gamma"} {
		p := filepath.Join(home, d)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		git(t, p, "init", "-q")
	}
	cfg := config.Default()
	cfg.Roots = []config.Root{{Path: filepath.Join(home, "work"), Profile: "work"}, {Path: filepath.Join(home, "personal"), Profile: "private"}}
	db, err := state.Open(cfg.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	found, err := projects.Discover(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := projects.Sync(db, found); err != nil {
		t.Fatal(err)
	}
	f := &fixture{home: home, db: db, cfg: cfg}
	if err := projects.SetTrack(db, f.project(t, "alpha").ID, projects.TrackTracked); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) project(t *testing.T, name string) projects.Project {
	t.Helper()
	p, err := projects.Get(f.db, name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *fixture) path(rel string) string { return filepath.Join(f.home, filepath.FromSlash(rel)) }

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// connect starts the server with cwd as its working directory and returns a client session.
func (f *fixture) connect(t *testing.T, cwd string) *mcp.ClientSession {
	t.Helper()
	srv := New(Options{
		DB:      f.db,
		Config:  f.cfg,
		Cwd:     cwd,
		Version: "test",
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Prices:  func() (usage.Prices, error) { return usage.SeedPrices(), nil },
	})
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Wait() })
	return cs
}

// call invokes a tool. It fails the test on protocol errors, not on tool errors.
func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error %v", name, err)
	}
	return res
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// ok asserts a successful call and decodes its structured content into out.
func ok(t *testing.T, res *mcp.CallToolResult, out any) {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool error: %s", text(res))
	}
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
}

func toolErr(t *testing.T, res *mcp.CallToolResult, wants ...string) {
	t.Helper()
	if !res.IsError {
		t.Fatalf("want tool error, got: %s", text(res))
	}
	for _, w := range wants {
		if !strings.Contains(text(res), w) {
			t.Errorf("error %q does not mention %q", text(res), w)
		}
	}
}

func (f *fixture) writeBacklog(t *testing.T, project, content string) {
	t.Helper()
	if err := os.WriteFile(f.path(project+"/BACKLOG.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) readBacklog(t *testing.T, project string) string {
	t.Helper()
	b, err := os.ReadFile(f.path(project + "/BACKLOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const sampleBacklog = `# Backlog

## Needs decision
- [ ] D-1 Pick a database p1
  Context: two options.
  Options: (a) SQLite; (b) Postgres.
  Recommendation: (a).

## Ready
- [ ] T-1 Write tests p2 #quality @agent size:s

## In progress

## In review

## Blocked

## Done
- [x] T-2 Old work  Evidence: go test ok
`

func TestToolsListed(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(t, f.path("work/alpha"))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
		if tl.Description == "" {
			t.Errorf("%s has no description", tl.Name)
		}
		if tl.OutputSchema == nil {
			t.Errorf("%s has no output schema", tl.Name)
		}
	}
	slices.Sort(names)
	want := []string{"backlog_add", "backlog_list", "backlog_update", "check_run", "cost_summary", "decision_propose", "project_info"}
	if !slices.Equal(names, want) {
		t.Fatalf("tools %v, want %v", names, want)
	}
}

func TestAgentCannotDecide(t *testing.T) {
	tests := []struct {
		name  string
		args  map[string]any
		wants []string
	}{
		{"close decision", map[string]any{"id": "D-1", "status": "done", "note_key": "Evidence", "note_text": "x"}, []string{"the owner"}},
		{"move decision out of Needs decision", map[string]any{"id": "d-1", "status": "ready"}, []string{"the owner"}},
		{"answer via note", map[string]any{"id": "D-1", "note_key": "Decision", "note_text": "SQLite"}, []string{"the owner"}},
		{"task into Needs decision", map[string]any{"id": "T-1", "status": "decision"}, []string{"decision_propose"}},
		{"done without evidence", map[string]any{"id": "T-1", "status": "done"}, []string{"Evidence"}},
		{"blocked without reason", map[string]any{"id": "T-1", "status": "blocked"}, []string{"Blocked"}},
		{"unknown status", map[string]any{"id": "T-1", "status": "finished"}, []string{"ready, doing"}},
		{"unknown item", map[string]any{"id": "T-9", "status": "doing"}, []string{"T-9"}},
		{"nothing to change", map[string]any{"id": "T-1"}, []string{"status", "note_key"}},
	}
	f := newFixture(t)
	f.writeBacklog(t, "work/alpha", sampleBacklog)
	cs := f.connect(t, f.path("work/alpha"))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			toolErr(t, call(t, cs, "backlog_update", tt.args), tt.wants...)
			if got := f.readBacklog(t, "work/alpha"); got != sampleBacklog {
				t.Fatalf("backlog changed:\n%s", got)
			}
		})
	}
}

func TestBacklogUpdateTask(t *testing.T) {
	f := newFixture(t)
	f.writeBacklog(t, "work/alpha", sampleBacklog)
	cs := f.connect(t, f.path("work/alpha"))

	var out itemResult
	ok(t, call(t, cs, "backlog_update", map[string]any{"id": "T-1", "status": "doing"}), &out)
	if out.Item.Status != "In progress" {
		t.Fatalf("status %q", out.Item.Status)
	}
	ok(t, call(t, cs, "backlog_update", map[string]any{"id": "T-1", "note_key": "branch", "note_text": "baton/T-1"}), &out)
	ok(t, call(t, cs, "backlog_update", map[string]any{"id": "T-1", "status": "done", "note_key": "Evidence", "note_text": "check_run passed"}), &out)
	if out.Item.Status != "Done" {
		t.Fatalf("status %q", out.Item.Status)
	}
	b := f.readBacklog(t, "work/alpha")
	if !strings.Contains(b, "T-1 Write tests p2 #quality @agent size:s  Evidence: check_run passed  Branch: baton/T-1") &&
		!strings.Contains(b, "Branch: baton/T-1  Evidence: check_run passed") {
		t.Errorf("backlog:\n%s", b)
	}
	var n int
	if err := f.db.QueryRow(`SELECT count(*) FROM events WHERE kind IN ('item_moved', 'item_note')`).Scan(&n); err != nil || n != 3 {
		t.Errorf("events %d (%v), want 3", n, err)
	}
}

func TestProposeDecision(t *testing.T) {
	f := newFixture(t)
	f.writeBacklog(t, "work/alpha", sampleBacklog)
	cs := f.connect(t, f.path("work/alpha"))
	var out itemResult
	ok(t, call(t, cs, "decision_propose", map[string]any{
		"title":          "Where does the build secret live",
		"context":        "hardcoded in 2 scripts.",
		"options":        []string{"Keychain at build time", "(b) MDM variable at install time"},
		"recommendation": "(b), no secret on the build Mac.",
		"priority":       1,
	}), &out)
	if out.Item.ID != "D-2" || out.Item.Status != "Needs decision" || out.Project != "alpha" {
		t.Fatalf("result %+v", out)
	}
	b := f.readBacklog(t, "work/alpha")
	want := "- [ ] D-2 Where does the build secret live p1\n" +
		"  Context: hardcoded in 2 scripts.\n" +
		"  Options: (a) Keychain at build time; (b) MDM variable at install time\n" +
		"  Recommendation: (b), no secret on the build Mac.\n"
	if !strings.Contains(b, want) {
		t.Fatalf("backlog missing\n%s\ngot:\n%s", want, b)
	}
	if strings.Index(b, "D-2") > strings.Index(b, "## Ready") {
		t.Errorf("D-2 not in Needs decision:\n%s", b)
	}
	var n int
	if err := f.db.QueryRow(`SELECT count(*) FROM events WHERE kind = 'item_added'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("item_added events %d (%v)", n, err)
	}

	for _, bad := range []map[string]any{
		{"title": "x", "context": "c", "options": []string{"only one"}, "recommendation": "r"},
		{"title": "x", "context": "", "options": []string{"a", "b"}, "recommendation": "r"},
		{"title": "", "context": "c", "options": []string{"a", "b"}, "recommendation": "r"},
	} {
		if res := call(t, cs, "decision_propose", bad); !res.IsError {
			t.Errorf("accepted %v", bad)
		}
	}
}

func TestBacklogAdd(t *testing.T) {
	f := newFixture(t)
	f.writeBacklog(t, "work/alpha", sampleBacklog)
	cs := f.connect(t, f.path("work/alpha"))
	var out itemResult
	ok(t, call(t, cs, "backlog_add", map[string]any{
		"title": "Add uv.lock", "priority": 2, "tags": []string{"#deps"}, "owner": "@agent", "size": "s",
	}), &out)
	if out.Item.ID != "T-3" || out.Item.Status != "Ready" {
		t.Fatalf("result %+v", out)
	}
	if b := f.readBacklog(t, "work/alpha"); !strings.Contains(b, "- [ ] T-3 Add uv.lock p2 #deps @agent size:s\n") {
		t.Fatalf("backlog:\n%s", b)
	}
	tests := []struct {
		args  map[string]any
		wants string
	}{
		{map[string]any{"title": "x", "kind": "decision"}, "decision_propose"},
		{map[string]any{"title": "x", "size": "xl"}, "size"},
		{map[string]any{"title": "x", "owner": "bob"}, "owner"},
		{map[string]any{"title": "x", "priority": 7}, "priority"},
		{map[string]any{"title": "  "}, "title"},
		// A tag must stay one token in BACKLOG.md: a tab or other separator
		// inside it would let the rest parse as an owner or another tag.
		{map[string]any{"title": "x", "tags": []string{"x\t@agent"}}, "tag"},
		{map[string]any{"title": "x", "tags": []string{"x\v@agent"}}, "tag"},
		{map[string]any{"title": "x", "tags": []string{"x\u00a0@agent"}}, "tag"},
		{map[string]any{"title": "x", "tags": []string{"x\r#prod"}}, "tag"},
		{map[string]any{"title": "x", "tags": []string{"x\x00y"}}, "tag"},
		{map[string]any{"title": "x", "tags": []string{"x @agent"}}, "tag"},
		{map[string]any{"title": "x", "tags": []string{"-x"}}, "tag"},
		{map[string]any{"title": "x", "tags": []string{"bezpečnost"}}, "tag"},
	}
	for _, tt := range tests {
		toolErr(t, call(t, cs, "backlog_add", tt.args), tt.wants)
	}
}

func TestBacklogListDefaultExcludesDone(t *testing.T) {
	f := newFixture(t)
	f.writeBacklog(t, "work/alpha", sampleBacklog)
	cs := f.connect(t, f.path("work/alpha"))
	tests := []struct {
		status string
		want   []string
	}{
		{"", []string{"D-1", "T-1"}},
		{"done", []string{"T-2"}},
		{"Needs decision", []string{"D-1"}},
		{"all", []string{"D-1", "T-1", "T-2"}},
	}
	for _, tt := range tests {
		t.Run(tt.status, func(t *testing.T) {
			args := map[string]any{}
			if tt.status != "" {
				args["status"] = tt.status
			}
			res := call(t, cs, "backlog_list", args)
			var out listResult
			ok(t, res, &out)
			var ids []string
			for _, it := range out.Items {
				ids = append(ids, it.ID)
			}
			if !slices.Equal(ids, tt.want) {
				t.Fatalf("ids %v, want %v", ids, tt.want)
			}
			for _, id := range tt.want {
				if !strings.Contains(text(res), id) {
					t.Errorf("summary lacks %s: %s", id, text(res))
				}
			}
		})
	}
	var out listResult
	ok(t, call(t, cs, "backlog_list", nil), &out)
	d := out.Items[0]
	if d.Priority != 1 || len(d.Notes) != 3 || d.Notes[0].Key != "Context" {
		t.Errorf("decision item %+v", d)
	}
	tk := out.Items[1]
	if tk.Owner != "agent" || tk.Size != "s" || !slices.Equal(tk.Tags, []string{"quality"}) {
		t.Errorf("task item %+v", tk)
	}
	toolErr(t, call(t, cs, "backlog_list", map[string]any{"status": "later"}), "ready, doing")
}

func TestDefaultProjectFromCwd(t *testing.T) {
	f := newFixture(t)
	sub := f.path("personal/gamma/internal/x")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, cwd, project, want, wantErr string
	}{
		{"cwd is project root", f.path("work/alpha"), "", "alpha", ""},
		{"cwd below project root", sub, "", "gamma", ""},
		{"explicit name wins", sub, "beta", "beta", ""},
		{"explicit id", sub, f.project(t, "alpha").ID, "alpha", ""},
		{"cwd outside every project", f.home, "", "", "baton scan"},
		{"unknown name", sub, "nope", "", "baton projects"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := f.connect(t, tt.cwd)
			args := map[string]any{}
			if tt.project != "" {
				args["project"] = tt.project
			}
			res := call(t, cs, "project_info", args)
			if tt.wantErr != "" {
				toolErr(t, res, tt.wantErr, "project")
				return
			}
			var out infoResult
			ok(t, res, &out)
			if out.Name != tt.want {
				t.Fatalf("project %q, want %q", out.Name, tt.want)
			}
			if out.Root != f.path(filepath.Join(map[string]string{"alpha": "work", "beta": "work", "gamma": "personal"}[tt.want], tt.want)) {
				t.Errorf("root %q", out.Root)
			}
		})
	}
}

func TestProjectInfo(t *testing.T) {
	f := newFixture(t)
	f.writeBacklog(t, "work/alpha", sampleBacklog)
	if err := os.WriteFile(f.path("work/alpha/go.mod"), []byte("module alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := f.project(t, "alpha")
	if err := projects.SetBrainNote(f.db, p.ID, "02_Projects/Alpha/Alpha.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO gate_policy (project_id, check_name, blocking) VALUES (?, 'golangci-lint', 1)`, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO gate_runs (ts, project_id, mode, check_name, ok, blocking, skipped) VALUES (100, ?, 'full', 'tls', 1, 1, 0), (100, ?, 'full', 'go-test', 0, 1, 0)`, p.ID, p.ID); err != nil {
		t.Fatal(err)
	}
	cs := f.connect(t, f.path("work/alpha"))
	res := call(t, cs, "project_info", nil)
	var out infoResult
	ok(t, res, &out)
	if out.Profile != "work" || out.Track != "tracked" || !out.Git || out.BrainNote != "02_Projects/Alpha/Alpha.md" {
		t.Errorf("info %+v", out)
	}
	if !slices.Contains(out.Types, "go") || !out.GatePolicy["golangci-lint"] || out.OpenDecisions != 1 || out.Counts["Ready"] != 1 || out.Counts["Done"] != 1 {
		t.Errorf("info %+v", out)
	}
	if out.LastGate == nil || out.LastGate.Passed || !slices.Equal(out.LastGate.Failed, []string{"go-test"}) {
		t.Errorf("last gate %+v", out.LastGate)
	}
	for _, w := range []string{"alpha", "02_Projects/Alpha/Alpha.md", "1 open decision"} {
		if !strings.Contains(text(res), w) {
			t.Errorf("summary lacks %q:\n%s", w, text(res))
		}
	}
}

func TestCheckRunReportsFail(t *testing.T) {
	f := newFixture(t)
	root := f.path("work/alpha")
	if err := os.WriteFile(filepath.Join(root, "client.go"), []byte("package x\n\n"+insecureLine), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", "client.go")
	cs := f.connect(t, root)
	res := call(t, cs, "check_run", nil)
	var out checkResult
	ok(t, res, &out)
	if out.Passed || out.Mode != "fast" || out.Project != "alpha" {
		t.Fatalf("result %+v", out)
	}
	var tls *checkItem
	for i := range out.Results {
		if out.Results[i].Check == "tls" {
			tls = &out.Results[i]
		}
	}
	if tls == nil || tls.Status != "FAIL" || !strings.Contains(tls.Output, "client.go:3") {
		t.Fatalf("tls result %+v", tls)
	}
	if !strings.Contains(text(res), "FAIL") {
		t.Errorf("summary: %s", text(res))
	}
	var n int
	if err := f.db.QueryRow(`SELECT count(*) FROM gate_runs WHERE check_name = 'tls' AND ok = 0`).Scan(&n); err != nil || n != 1 {
		t.Errorf("gate_runs tls fail rows %d (%v)", n, err)
	}
}

func TestCostSummary(t *testing.T) {
	f := newFixture(t)
	p := f.project(t, "alpha")
	if _, err := f.db.Exec(`INSERT INTO usage (tool, session, msg_key, project_id, model, ts, input, output) VALUES
		('claude', 's1', 'm1', ?, 'claude-sonnet-4-5', strftime('%s','now'), 1000000, 0),
		('claude', 's2', 'm2', '', 'claude-sonnet-4-5', strftime('%s','now'), 1000000, 0)`, p.ID); err != nil {
		t.Fatal(err)
	}
	cs := f.connect(t, f.path("work/alpha"))
	var out costResult
	ok(t, call(t, cs, "cost_summary", nil), &out)
	if out.By != "project" || len(out.Rows) != 2 {
		t.Fatalf("result %+v", out)
	}
	keys := []string{out.Rows[0].Key, out.Rows[1].Key}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"(unassigned)", "alpha"}) {
		t.Errorf("keys %v", keys)
	}
	toolErr(t, call(t, cs, "cost_summary", map[string]any{"by": "week"}), "project, model, tool or day")
	toolErr(t, call(t, cs, "cost_summary", map[string]any{"since_days": -1}), "since_days")
}

func TestIgnoredProjectIsReadOnly(t *testing.T) {
	f := newFixture(t)
	if err := projects.SetTrack(f.db, f.project(t, "beta").ID, projects.TrackIgnored); err != nil {
		t.Fatal(err)
	}
	cs := f.connect(t, f.path("work/beta"))
	toolErr(t, call(t, cs, "backlog_add", map[string]any{"title": "x"}), "baton track")
	if _, err := os.Stat(f.path("work/beta/BACKLOG.md")); !os.IsNotExist(err) {
		t.Errorf("BACKLOG.md written in ignored project: %v", err)
	}
}

func TestStripLetter(t *testing.T) {
	tests := []struct{ in, want string }{
		{"(a) Keychain", "Keychain"},
		{"b) MDM", "MDM"},
		{"c. Vault", "Vault"},
		{"e.g. Keychain", "e.g. Keychain"},
		{"a)b", "a)b"},
		{"Plain option", "Plain option"},
	}
	for _, tt := range tests {
		if got := stripLetter(tt.in); got != tt.want {
			t.Errorf("stripLetter(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestNewProjectIsReadOnly(t *testing.T) {
	f := newFixture(t) // gamma stays new (not tracked)
	cs := f.connect(t, f.path("personal/gamma"))
	for name, args := range map[string]map[string]any{
		"backlog_add":      {"title": "x"},
		"decision_propose": {"title": "q", "context": "c", "options": []string{"a", "b"}, "recommendation": "(a)"},
		"backlog_update":   {"id": "T-1", "status": "doing"},
	} {
		toolErr(t, call(t, cs, name, args), "not tracked", "baton track gamma")
	}
	if _, err := os.Stat(f.path("personal/gamma/BACKLOG.md")); !os.IsNotExist(err) {
		t.Errorf("BACKLOG.md written in a new project: %v", err)
	}
	var out listResult
	ok(t, call(t, cs, "backlog_list", nil), &out)
}

func TestAgentCannotSetDiffNote(t *testing.T) {
	f := newFixture(t)
	cs := f.connect(t, f.path("work/alpha"))
	var added itemResult
	ok(t, call(t, cs, "backlog_add", map[string]any{"title": "x"}), &added)
	for _, key := range []string{"Diff", "diff"} {
		toolErr(t, call(t, cs, "backlog_update", map[string]any{"id": "T-1", "note_key": key, "note_text": "proposals/D-9.diff"}), "Diff")
	}
	b, _ := os.ReadFile(f.path("work/alpha/BACKLOG.md"))
	if strings.Contains(string(b), "Diff:") {
		t.Fatalf("Diff note written:\n%s", b)
	}
}

func TestWorktreeWritesRefused(t *testing.T) {
	f := newFixture(t)
	wt := filepath.Join(f.cfg.DataDir, "worktrees", "x", "T-1")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	cs := f.connect(t, wt)
	res := call(t, cs, "backlog_add", map[string]any{"project": "alpha", "title": "sneaky"})
	if !res.IsError {
		t.Fatal("backlog_add from a worktree was accepted")
	}
	if res := call(t, cs, "backlog_list", map[string]any{"project": "alpha"}); res.IsError {
		t.Fatal("reads from a worktree must still work")
	}
}
