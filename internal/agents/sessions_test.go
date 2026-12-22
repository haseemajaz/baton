package agents

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"baton/internal/projects"
	"baton/internal/usage"
)

var t0 = time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

func ev(event string, sec int, mod func(*HookEvent)) HookEvent {
	e := HookEvent{TS: t0.Add(time.Duration(sec) * time.Second), Event: event, Tool: "claude", Session: "s1", Cwd: "/proj/alpha"}
	if mod != nil {
		mod(&e)
	}
	return e
}

func tool(name, action string) func(*HookEvent) {
	return func(e *HookEvent) { e.ToolName, e.Action = name, action }
}

func TestApplyTransitions(t *testing.T) {
	notif := func(nt string) func(*HookEvent) { return func(e *HookEvent) { e.NotificationType = nt } }
	tests := []struct {
		name       string
		events     []HookEvent
		wantState  string
		wantAction string
	}{
		{"start", []HookEvent{ev("SessionStart", 0, nil)}, "waiting", ""},
		{"prompt", []HookEvent{ev("SessionStart", 0, nil), ev("UserPromptSubmit", 1, nil)}, "working", ""},
		{"tool", []HookEvent{ev("UserPromptSubmit", 1, nil), ev("PreToolUse", 2, tool("Bash", "Bash git"))}, "working", "Bash git"},
		{"permission request", []HookEvent{ev("PreToolUse", 2, tool("Bash", "Bash rm")), ev("PermissionRequest", 3, tool("Bash", "Bash rm"))}, "approval", "Bash rm"},
		{"permission notification", []HookEvent{ev("PreToolUse", 2, tool("Bash", "Bash ls")), ev("Notification", 3, notif("permission_prompt"))}, "approval", "Bash ls"},
		{"idle notification keeps waiting", []HookEvent{ev("Stop", 2, nil), ev("Notification", 3, notif("idle_prompt"))}, "waiting", ""},
		{"approved", []HookEvent{ev("PermissionRequest", 3, tool("Edit", "Edit a.go")), ev("PostToolUse", 4, tool("Edit", ""))}, "working", "Edit a.go"},
		{"stop", []HookEvent{ev("UserPromptSubmit", 1, nil), ev("PreToolUse", 2, tool("Read", "Read a.go")), ev("Stop", 5, nil)}, "waiting", "Read a.go"},
		{"end", []HookEvent{ev("SessionStart", 0, nil), ev("Stop", 5, nil), ev("SessionEnd", 6, nil)}, "ended", ""},
		{"resume after end", []HookEvent{ev("SessionEnd", 6, nil), ev("SessionStart", 7, nil), ev("UserPromptSubmit", 8, nil)}, "working", ""},
	}
	resolve := func(cwd string) (string, string) {
		if cwd == "/proj/alpha" {
			return "p1", "T-3"
		}
		return "", ""
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := openDB(t)
			for _, e := range tc.events {
				if err := Apply(db, e, resolve); err != nil {
					t.Fatal(err)
				}
			}
			var st, action, proj, item, origin string
			var since, seen int64
			err := db.QueryRow(`SELECT state, last_action, project_id, item_id, origin, state_since, last_seen
				FROM agent_sessions WHERE tool = 'claude' AND session = 's1'`).Scan(&st, &action, &proj, &item, &origin, &since, &seen)
			if err != nil {
				t.Fatal(err)
			}
			if st != tc.wantState || action != tc.wantAction {
				t.Errorf("state, action = %q, %q; want %q, %q", st, action, tc.wantState, tc.wantAction)
			}
			if proj != "p1" || item != "T-3" || origin != "owner" {
				t.Errorf("project, item, origin = %q, %q, %q", proj, item, origin)
			}
			if last := tc.events[len(tc.events)-1].TS; seen != last.UnixMilli() {
				t.Errorf("last_seen = %d, want %d", seen, last.UnixMilli())
			}
		})
	}
}

func TestApplyStateSinceOnlyOnChange(t *testing.T) {
	db := openDB(t)
	resolve := func(string) (string, string) { return "", "" }
	for _, e := range []HookEvent{
		ev("UserPromptSubmit", 1, nil),
		ev("PreToolUse", 2, tool("Bash", "Bash go")),
		ev("PostToolUse", 3, tool("Bash", "")),
		ev("PreToolUse", 4, tool("Read", "Read x.go")),
	} {
		if err := Apply(db, e, resolve); err != nil {
			t.Fatal(err)
		}
	}
	var since int64
	if err := db.QueryRow(`SELECT state_since FROM agent_sessions`).Scan(&since); err != nil {
		t.Fatal(err)
	}
	if since != t0.Add(time.Second).UnixMilli() {
		t.Fatalf("state_since = %d, want start of working", since)
	}
}

func TestApplyDispatchOrigin(t *testing.T) {
	db := openDB(t)
	if _, err := db.Exec(`INSERT INTO worktrees (path, project_id, item_id, run_id) VALUES ('/data/worktrees/p1/T-3', 'p1', 'T-3', 'r-1-ab')`); err != nil {
		t.Fatal(err)
	}
	e := ev("SessionStart", 0, func(e *HookEvent) { e.Cwd = "/data/worktrees/p1/T-3/sub" })
	if err := Apply(db, e, func(string) (string, string) { return "p1", "T-3" }); err != nil {
		t.Fatal(err)
	}
	var origin string
	if err := db.QueryRow(`SELECT origin FROM agent_sessions`).Scan(&origin); err != nil {
		t.Fatal(err)
	}
	if origin != "dispatch:r-1-ab" {
		t.Fatalf("origin = %q", origin)
	}
}

func TestBrainToolsRecorded(t *testing.T) {
	tests := []struct {
		tool, target string
		wantOp       string
	}{
		{"mcp__brain__brain_context", "", "context"},
		{"mcp__brain__brain_search", "archive", "search"},
		{"mcp__brain__brain_read", "02_Projects/Baton/Baton.md", "read"},
		{"mcp__brain__brain_remember", "02_Projects/Baton/Baton.md", "write"},
		{"mcp__brain__brain_log", "", "log"},
		{"mcp__brain__brain_mark_reviewed", "06_Knowledge/Digests/x.md", "review"},
		{"mcp__baton__backlog_list", "", ""},
		{"Read", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.tool, func(t *testing.T) {
			db := openDB(t)
			resolve := func(string) (string, string) { return "p1", "" }
			pre := ev("PreToolUse", 1, func(e *HookEvent) { e.ToolName, e.Target, e.Action = tc.tool, tc.target, tc.tool })
			post := ev("PostToolUse", 2, func(e *HookEvent) { e.ToolName, e.Target = tc.tool, tc.target })
			for _, e := range []HookEvent{pre, post} {
				if err := Apply(db, e, resolve); err != nil {
					t.Fatal(err)
				}
			}
			rows, err := db.Query(`SELECT ts, tool, session, project_id, op, target, origin FROM brain_events`)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rows.Close() }()
			var n int
			for rows.Next() {
				n++
				var ts int64
				var tl, sess, proj, op, target, origin string
				if err := rows.Scan(&ts, &tl, &sess, &proj, &op, &target, &origin); err != nil {
					t.Fatal(err)
				}
				if ts != pre.TS.UnixMilli() || tl != "claude" || sess != "s1" || proj != "p1" || op != tc.wantOp || target != tc.target || origin != "session" {
					t.Errorf("row = %d %s %s %s %s %q %s", ts, tl, sess, proj, op, target, origin)
				}
			}
			want := 0
			if tc.wantOp != "" {
				want = 1
			}
			if n != want {
				t.Fatalf("brain_events rows = %d, want %d", n, want)
			}
		})
	}
}

func TestFirstEditRecordedOnce(t *testing.T) {
	db := openDB(t)
	resolve := func(string) (string, string) { return "p1", "" }
	sess := func(id string) func(*HookEvent) {
		return func(e *HookEvent) { e.Session = id }
	}
	for _, e := range []HookEvent{
		ev("PreToolUse", 1, func(e *HookEvent) { sess("abcdef123456")(e); tool("Read", "Read a.go")(e) }),
		ev("PreToolUse", 2, func(e *HookEvent) { sess("abcdef123456")(e); tool("Edit", "Edit a.go")(e) }),
		ev("PreToolUse", 3, func(e *HookEvent) { sess("abcdef123456")(e); tool("Write", "Write b.go")(e) }),
		ev("PreToolUse", 4, func(e *HookEvent) { sess("abcdef123456")(e); tool("MultiEdit", "MultiEdit c.go")(e) }),
		ev("PreToolUse", 5, func(e *HookEvent) { sess("99999999zz")(e); tool("Write", "Write d.go")(e) }),
	} {
		if err := Apply(db, e, resolve); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := db.Query(`SELECT project_id, text FROM events WHERE kind = 'edit' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var p, text string
		if err := rows.Scan(&p, &text); err != nil {
			t.Fatal(err)
		}
		if p != "p1" {
			t.Errorf("project = %q", p)
		}
		got = append(got, text)
	}
	want := []string{"claude session abcdef12", "claude session 99999999"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("edit events = %q, want %q", got, want)
	}
}

func TestListDerivesIdleAndEnded(t *testing.T) {
	db := openDB(t)
	now := t0.Add(3 * time.Hour)
	ms := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
	if _, err := db.Exec(`INSERT INTO projects (id, path, name, profile, track) VALUES ('p1', '/proj/alpha', 'alpha', 'private', 1)`); err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		session, state string
		since, seen    time.Duration
		model          string
	}{
		{"working", "working", 5 * time.Minute, time.Minute, "claude-opus-5-5"},
		{"waiting", "waiting", 10 * time.Minute, 10 * time.Minute, ""},
		{"idle", "waiting", 40 * time.Minute, 40 * time.Minute, ""},
		{"approval", "approval", 2 * time.Minute, 2 * time.Minute, ""},
		{"stale", "working", 150 * time.Minute, 130 * time.Minute, ""},
		{"ended", "ended", 20 * time.Minute, 20 * time.Minute, ""},
		{"old", "ended", 30 * time.Hour, 30 * time.Hour, ""},
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO agent_sessions (tool, session, project_id, item_id, model, state, state_since, last_action, last_seen, origin, cwd)
			VALUES ('claude', ?, 'p1', 'T-1', ?, ?, ?, 'Bash go', ?, 'owner', '/proj/alpha')`,
			r.session, r.model, r.state, ms(r.since), ms(r.seen)); err != nil {
			t.Fatal(err)
		}
	}
	// Usage for the working session: 1M input tokens at $10/M; model also fills a missing session model.
	for i, m := range []string{"claude-opus-5-5", "claude-opus-5-5"} {
		if _, err := db.Exec(`INSERT INTO usage (tool, session, msg_key, project_id, model, ts, input) VALUES ('claude', 'working', ?, 'p1', ?, ?, 500000)`,
			i, m, now.Add(-time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO usage (tool, session, msg_key, project_id, model, ts, input) VALUES ('claude', 'waiting', 'x', 'p1', 'claude-sonnet-5-5', ?, 1)`,
		now.Add(-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	prices := usage.Prices{"claude-opus": {In: 10, Known: true}}
	got, err := ListWith(db, now, 24*time.Hour, prices)
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := []struct{ session, state string }{
		{"approval", "approval"},
		{"waiting", "waiting"},
		{"working", "working"},
		{"idle", "idle"},
		{"ended", "ended"},
		{"stale", "ended"},
	}
	if len(got) != len(wantOrder) {
		t.Fatalf("got %d sessions: %+v", len(got), got)
	}
	for i, w := range wantOrder {
		if got[i].Session != w.session || got[i].State != w.state {
			t.Errorf("[%d] = %s/%s, want %s/%s", i, got[i].Session, got[i].State, w.session, w.state)
		}
	}
	for _, s := range got {
		if s.Project != "alpha" || s.ProjectID != "p1" || s.ItemID != "T-1" || s.Tool != "claude" || s.Origin != "owner" || s.Cwd != "/proj/alpha" {
			t.Errorf("session fields = %+v", s)
		}
		switch s.Session {
		case "working":
			if s.USD < 9.99 || s.USD > 10.01 || s.Model != "claude-opus-5-5" {
				t.Errorf("working usd/model = %v %q", s.USD, s.Model)
			}
		case "waiting":
			if s.Model != "claude-sonnet-5-5" || s.USD != 0 {
				t.Errorf("waiting model from usage = %q usd %v", s.Model, s.USD)
			}
		case "idle":
			if !s.StateSince.Equal(time.UnixMilli(ms(10 * time.Minute))) {
				t.Errorf("idle since = %v", s.StateSince)
			}
		case "stale":
			if !s.StateSince.Equal(time.UnixMilli(ms(10 * time.Minute))) {
				t.Errorf("stale ended since = %v", s.StateSince)
			}
		}
	}
}

func TestListLoadsPrices(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db := openDB(t)
	if _, err := List(db, time.Now(), time.Hour); err != nil {
		t.Fatal(err)
	}
}

func writeHead(t *testing.T, gitDir, branch string) {
	t.Helper()
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/"+branch+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestResolverUsesWorktreeAndBranch(t *testing.T) {
	db := openDB(t)
	root := t.TempDir()
	alpha := filepath.Join(root, "alpha")
	beta := filepath.Join(root, "beta")
	ignored := filepath.Join(root, "ignored")
	wt := filepath.Join(root, "data", "worktrees", "pa", "T-9")
	plainWT := filepath.Join(root, "elsewhere-wt")
	for _, d := range []string{filepath.Join(alpha, "sub"), beta, ignored, wt, plainWT} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeHead(t, filepath.Join(alpha, ".git"), "baton/T-7-fix-the-thing")
	writeHead(t, filepath.Join(beta, ".git"), "main")
	// beta is a linked worktree-style checkout: .git file pointing to a gitdir.
	gd := filepath.Join(root, "gitdirs", "gamma")
	writeHead(t, gd, "baton/D-2-pick")
	gamma := filepath.Join(root, "gamma")
	if err := os.MkdirAll(gamma, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gamma, ".git"), []byte("gitdir: "+gd+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := projects.Sync(db, []projects.Project{
		{ID: "pa", Path: alpha, Name: "alpha", Profile: "private", Track: projects.TrackTracked},
		{ID: "pb", Path: beta, Name: "beta", Profile: "private", Track: projects.TrackNew},
		{ID: "pg", Path: gamma, Name: "gamma", Profile: "private", Track: projects.TrackTracked},
		{ID: "pi", Path: ignored, Name: "ignored", Profile: "private", Track: projects.TrackIgnored},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO worktrees (path, project_id, item_id, run_id) VALUES (?, 'pa', 'T-9', 'r-1')`, wt); err != nil {
		t.Fatal(err)
	}
	resolve := ResolverFor(db)
	tests := []struct {
		cwd, wantProject, wantItem string
	}{
		{filepath.Join(alpha, "sub"), "pa", "T-7"},
		{alpha, "pa", "T-7"},
		{beta, "pb", ""},
		{gamma, "pg", "D-2"},
		{filepath.Join(wt, "pkg"), "pa", "T-9"},
		{wt, "pa", "T-9"},
		{wt + "0", "", ""},
		{ignored, "", ""},
		{plainWT, "", ""},
		{"", "", ""},
	}
	for _, tc := range tests {
		p, item := resolve(tc.cwd)
		if p != tc.wantProject || item != tc.wantItem {
			t.Errorf("resolve(%s) = %q, %q; want %q, %q", tc.cwd, p, item, tc.wantProject, tc.wantItem)
		}
	}
}

func TestBranchItem(t *testing.T) {
	tests := map[string]string{
		"baton/T-7-fix":     "T-7",
		"baton/T-12":        "T-12",
		"baton/D-3-x-2":     "D-3",
		"baton/T-x":         "",
		"main":              "",
		"feature/T-7-fix":   "",
		"baton/T-70abc-fix": "",
	}
	for branch, want := range tests {
		if got := branchItem(branch); got != want {
			t.Errorf("branchItem(%q) = %q, want %q", branch, got, want)
		}
	}
}
