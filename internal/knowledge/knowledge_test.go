package knowledge

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"baton/internal/brain"
	"baton/internal/gitenv/gitenvtest"
	"baton/internal/projects"
	"baton/internal/state"
)

func TestMain(m *testing.M) {
	gitenvtest.DropInjectedConfig()
	// Git in tests must not read the owner's global config (signing, hooks).
	_ = os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	_ = os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.Exit(m.Run())
}

func openDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func exec1(t *testing.T, db *state.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func brainEvent(t *testing.T, db *state.DB, ts time.Time, tool, session, project, op, target, origin string) {
	t.Helper()
	exec1(t, db, `INSERT INTO brain_events (ts, tool, session, project_id, op, target, origin) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		ts.UnixMilli(), tool, session, project, op, target, origin)
}

func agentSession(t *testing.T, db *state.DB, tool, session, project string, lastSeen time.Time) {
	t.Helper()
	exec1(t, db, `INSERT INTO agent_sessions (tool, session, project_id, state, state_since, last_seen) VALUES (?, ?, ?, 'waiting', ?, ?)`,
		tool, session, project, lastSeen.UnixMilli(), lastSeen.UnixMilli())
}

func editEvent(t *testing.T, db *state.DB, ts time.Time, project, text string) {
	t.Helper()
	exec1(t, db, `INSERT INTO events (ts, kind, project_id, text) VALUES (?, 'edit', ?, ?)`, ts.Unix(), project, text)
}

func writeFile(t *testing.T, p, body string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
}

// gitRepo creates a repo at dir with one commit per date.
func gitRepo(t *testing.T, dir string, dates ...time.Time) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	run := func(env []string, args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Env = append(os.Environ(), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run(nil, "init", "-q")
	for i, d := range dates {
		writeFile(t, filepath.Join(dir, "f.txt"), fmt.Sprint(i), time.Time{})
		run(nil, "add", "f.txt")
		ds := d.Format(time.RFC3339)
		run([]string{"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t",
			"GIT_COMMITTER_EMAIL=t@example.invalid", "GIT_AUTHOR_DATE=" + ds, "GIT_COMMITTER_DATE=" + ds},
			"commit", "-q", "-m", fmt.Sprint("c", i))
	}
}

func TestCoverageStale(t *testing.T) {
	db := openDB(t)
	now := time.Now().Truncate(time.Second)
	day := 24 * time.Hour
	base := t.TempDir()
	vault := brain.Vault{Root: filepath.Join(base, "vault"), LockDir: filepath.Join(base, "locks")}
	note := func(rel string, mtime time.Time) {
		writeFile(t, filepath.Join(vault.Root, filepath.FromSlash(rel)), "# n\n", mtime)
	}
	note("02_Projects/Old/Old.md", now.Add(-60*day))
	note("02_Projects/Busy/Busy.md", now.Add(-3*time.Hour))
	note("02_Projects/Calm/Calm.md", now.Add(-3*time.Hour))
	note("02_Projects/Plain/Plain.md", now.Add(-90*day))
	note("02_Projects/Gamma Ray/Gamma Ray.md", now)

	dir := func(name string) string { return filepath.Join(base, "repos", name) }
	gitRepo(t, dir("old"), now.Add(-day))
	var ten []time.Time
	for i := range 10 {
		ten = append(ten, now.Add(-2*time.Hour+time.Duration(i)*time.Minute))
	}
	gitRepo(t, dir("busy"), ten...)
	gitRepo(t, dir("calm"), now.Add(-2*time.Hour), now.Add(-time.Hour))
	if err := os.MkdirAll(dir("plain"), 0o755); err != nil { // linked note, no git
		t.Fatal(err)
	}
	gitRepo(t, dir("gamma-ray"), now.Add(-time.Hour)) // no note linked

	list := []projects.Project{
		{ID: "p-old", Name: "work/old", Profile: "work", Path: dir("old"), Git: true, BrainNote: "02_Projects/Old/Old.md"},
		{ID: "p-busy", Name: "busy", Profile: "private", Path: dir("busy"), Git: true, BrainNote: "02_Projects/Busy/Busy.md"},
		{ID: "p-calm", Name: "calm", Profile: "private", Path: dir("calm"), Git: true, BrainNote: "02_Projects/Calm/Calm.md"},
		{ID: "p-plain", Name: "plain", Profile: "private", Path: dir("plain"), BrainNote: "02_Projects/Plain/Plain.md"},
		{ID: "p-gamma", Name: "priv/gamma-ray", Profile: "private", Path: dir("gamma-ray"), Git: true},
		{ID: "p-gone", Name: "gone", Profile: "private", Path: dir("gone"), Git: true, BrainNote: "02_Projects/Gone/Gone.md"},
	}

	// Reads and writes of Old's note: two reads this week, one older, writes to the note
	// (without .md) and to its _History sibling; another note's read is not counted.
	brainEvent(t, db, now.Add(-day), "claude", "s1", "p-old", "read", "02_Projects/Old/Old.md", "session")
	brainEvent(t, db, now.Add(-2*day), "codex", "s2", "p-old", "read", "02_Projects/Old/Old.md", "session")
	brainEvent(t, db, now.Add(-8*day), "claude", "s3", "p-old", "read", "02_Projects/Old/Old.md", "session")
	brainEvent(t, db, now.Add(-day), "claude", "s1", "p-old", "write", "02_Projects/Old/Old", "session")
	brainEvent(t, db, now.Add(-day), "baton", "", "p-old", "write", "02_Projects/Old/Old_History.md", "baton")
	brainEvent(t, db, now.Add(-day), "claude", "s1", "p-old", "read", "02_Projects/Busy/Busy.md", "session")
	brainEvent(t, db, now.Add(-day), "claude", "s1", "p-old", "search", "02_Projects", "session")

	got, err := Coverage(db, vault, list, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(list) {
		t.Fatalf("got %d rows, want %d", len(got), len(list))
	}
	by := map[string]ProjectCoverage{}
	for _, c := range got {
		by[c.ProjectID] = c
	}
	tests := []struct {
		id             string
		stale          bool
		reads, writes  int
		hasCommit      bool
		hasNoteUpdated bool
	}{
		{"p-old", true, 2, 2, true, true},
		{"p-busy", true, 1, 0, true, true},
		{"p-calm", false, 0, 0, true, true},
		{"p-plain", false, 0, 0, false, true},
		{"p-gamma", false, 0, 0, true, false},
		{"p-gone", false, 0, 0, false, false},
	}
	for _, tc := range tests {
		c := by[tc.id]
		if c.Stale != tc.stale || c.Reads7d != tc.reads || c.Writes7d != tc.writes ||
			c.LastCommit.IsZero() == tc.hasCommit || c.NoteUpdated.IsZero() == tc.hasNoteUpdated {
			t.Errorf("%s = %+v, want stale=%v reads=%d writes=%d commit=%v noteUpdated=%v",
				tc.id, c, tc.stale, tc.reads, tc.writes, tc.hasCommit, tc.hasNoteUpdated)
		}
	}
	if c := by["p-old"]; c.Name != "work/old" || c.Profile != "work" || c.Note != "02_Projects/Old/Old.md" ||
		!c.LastCommit.Equal(now.Add(-day)) || !c.NoteUpdated.Equal(now.Add(-60*day)) {
		t.Errorf("p-old fields = %+v", c)
	}
	if s := by["p-gamma"].Suggestions; !reflect.DeepEqual(s, []string{"02_Projects/Gamma Ray/Gamma Ray.md"}) {
		t.Errorf("gamma suggestions = %v", s)
	}
	if s := by["p-old"].Suggestions; s == nil || len(s) != 0 {
		t.Errorf("linked project suggestions = %#v, want empty non-nil", s)
	}
}

func TestUsageCounts(t *testing.T) {
	db := openDB(t)
	now := time.Now().Truncate(time.Second)
	day := 24 * time.Hour
	since := now.Add(-7 * day)
	// s1: context + write, edits. s2: context, edits, no write (lesson lost). s3: edits + write,
	// no context. s4: nothing. old: outside the window.
	ids := map[string]string{
		"s1":  "aaaaaaaa-1111-2222-3333-444444444444",
		"s2":  "bbbbbbbb-1111-2222-3333-444444444444",
		"s3":  "cccccccc-1111-2222-3333-444444444444",
		"s4":  "dddddddd-1111-2222-3333-444444444444",
		"old": "eeeeeeee-1111-2222-3333-444444444444",
	}
	for k, id := range ids {
		seen := now.Add(-time.Hour)
		if k == "old" {
			seen = now.Add(-10 * day)
		}
		agentSession(t, db, "claude", id, "p", seen)
	}
	brainEvent(t, db, now.Add(-2*time.Hour), "claude", ids["s1"], "p", "context", "", "session")
	brainEvent(t, db, now.Add(-2*time.Hour), "claude", ids["s1"], "p", "write", "02_Projects/P/P.md", "session")
	brainEvent(t, db, now.Add(-2*time.Hour), "claude", ids["s2"], "p", "context", "", "session")
	brainEvent(t, db, now.Add(-2*time.Hour), "claude", ids["s3"], "p", "write", "06_Knowledge/Go.md", "session")
	brainEvent(t, db, now.Add(-10*day), "claude", ids["old"], "p", "context", "", "session")
	brainEvent(t, db, now.Add(-time.Hour), "baton", "", "p", "write", "02_Projects/P/P_History.md", "baton")
	for _, k := range []string{"s1", "s2", "s3"} {
		editEvent(t, db, now.Add(-90*time.Minute), "p", "Edit session "+ids[k][:8])
	}
	editEvent(t, db, now.Add(-10*day), "p", "Write session "+ids["old"][:8])
	// Reads: P.md three times, Go.md once, an old read of Go.md not counted.
	for range 3 {
		brainEvent(t, db, now.Add(-time.Hour), "claude", ids["s1"], "p", "read", "02_Projects/P/P.md", "session")
	}
	brainEvent(t, db, now.Add(-time.Hour), "codex", "x", "p", "read", "06_Knowledge/Go.md", "session")
	brainEvent(t, db, now.Add(-9*day), "codex", "x", "p", "read", "06_Knowledge/Go.md", "session")

	u, err := Usage(db, since)
	if err != nil {
		t.Fatal(err)
	}
	want := UsageStats{Sessions: 4, WithContext: 2, WithWrite: 2, CodeSessionsNoWrite: 1,
		TopNotes: []NoteCount{{Note: "02_Projects/P/P.md", Reads: 3}, {Note: "06_Knowledge/Go.md", Reads: 1}}}
	if !reflect.DeepEqual(u, want) {
		t.Errorf("usage = %+v\nwant    %+v", u, want)
	}
}

func TestUsageEmpty(t *testing.T) {
	u, err := Usage(openDB(t), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if u.Sessions != 0 || u.TopNotes == nil {
		t.Errorf("empty usage = %#v (top notes must be non-nil)", u)
	}
}

func TestFeed(t *testing.T) {
	db := openDB(t)
	if _, err := projects.Sync(db, []projects.Project{{ID: "p1", Path: "/x/alpha", Name: "work/alpha", Profile: "work"}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	brainEvent(t, db, now.Add(-3*time.Minute), "claude", "s1", "p1", "context", "", "session")
	brainEvent(t, db, now.Add(-2*time.Minute), "claude", "s1", "p1", "read", "02_Projects/Alpha Beta/Alpha Beta.md", "session")
	brainEvent(t, db, now.Add(-time.Minute), "codex", "s2", "", "search", "archive", "session")
	brainEvent(t, db, now, "baton", "", "p1", "write", "02_Projects/Alpha Beta/Alpha Beta_History.md", "baton")

	got, err := Feed(db, "Brain", 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d events, want 3", len(got))
	}
	tests := []struct {
		op, project, target, url string
	}{
		{"write", "work/alpha", "02_Projects/Alpha Beta/Alpha Beta_History.md",
			"obsidian://open?vault=Brain&file=02_Projects%2FAlpha%20Beta%2FAlpha%20Beta_History"},
		{"search", "", "archive", ""},
		{"read", "work/alpha", "02_Projects/Alpha Beta/Alpha Beta.md",
			"obsidian://open?vault=Brain&file=02_Projects%2FAlpha%20Beta%2FAlpha%20Beta"},
	}
	for i, tc := range tests {
		e := got[i]
		if e.Op != tc.op || e.Project != tc.project || e.Target != tc.target || e.ObsidianURL != tc.url {
			t.Errorf("event %d = %+v, want %+v", i, e, tc)
		}
	}
	if got[0].Origin != "baton" || got[0].Tool != "baton" || !got[0].TS.Equal(now) || got[2].Session != "s1" || got[2].ProjectID != "p1" {
		t.Errorf("fields = %+v / %+v", got[0], got[2])
	}
	all, err := Feed(db, "Brain", 0)
	if err != nil || len(all) != 4 {
		t.Errorf("Feed(0) = %d events, %v; want all 4", len(all), err)
	}
}

func TestObsidianURL(t *testing.T) {
	tests := []struct{ in, want string }{
		{"02_Projects/Baton/Baton.md", "obsidian://open?vault=Brain&file=02_Projects%2FBaton%2FBaton"},
		{"06_Knowledge/C++ & Go #1.md", "obsidian://open?vault=Brain&file=06_Knowledge%2FC%2B%2B%20%26%20Go%20%231"},
		{"", ""},
	}
	for _, tc := range tests {
		if got := ObsidianURL("Brain", tc.in); got != tc.want {
			t.Errorf("ObsidianURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := ObsidianURL("", "a.md"); got != "obsidian://open?file=a" {
		t.Errorf("no vault name: %q", got)
	}
	if got := ObsidianURL("My Notes", "a.md"); got != "obsidian://open?vault=My%20Notes&file=a" {
		t.Errorf("vault name with a space: %q", got)
	}
	if strings.Contains(ObsidianURL("Brain", "a b.md"), "+") {
		t.Error("spaces must be %20, not +")
	}
}
