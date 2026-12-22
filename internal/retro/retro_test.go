package retro

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/gitident"
	"baton/internal/projects"
	"baton/internal/state"
	"baton/internal/usage"
)

var testNow = time.Date(2026, 12, 20, 21, 0, 0, 0, time.Local)

const workflow = "# Workflow\n\n- one\n- two\n- three\n"

const seedBacklog = `# Backlog

## Needs decision
- [ ] D-1 Older proposal
  Diff: kit/proposals/D-1.diff

## Ready

## Done
`

type fixture struct {
	t     *testing.T
	home  string
	repo  string
	d     Deps
	calls int
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return string(out)
}

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// newFixture makes HOME, a git repo as the baton repo (kit/workflow.md,
// BACKLOG.md), the two workspace roots, a data dir and a vault.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := filepath.Join(home, "personal", "baton")
	hooks := filepath.Join(home, "nohooks")
	for _, d := range []string{repo, filepath.Join(home, "work"), filepath.Join(home, "vault"), hooks} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run(t, repo, "init", "-q", "-b", "main")
	run(t, repo, "config", "user.name", "Test")
	run(t, repo, "config", "user.email", "test@example.com")
	run(t, repo, "config", "commit.gpgsign", "false")
	run(t, repo, "config", "core.hooksPath", hooks)
	writeFile(t, filepath.Join(repo, "kit", "workflow.md"), workflow)
	writeFile(t, filepath.Join(repo, "kit", "skills", "verify", "SKILL.md"), "# Verify\n\nRun baton check.\n")
	writeFile(t, filepath.Join(repo, "BACKLOG.md"), seedBacklog)
	run(t, repo, "add", ".")
	run(t, repo, "commit", "-q", "-m", "init")

	db, err := state.Open(filepath.Join(home, "data", "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Default()
	cfg.DataDir = filepath.Join(home, "data")
	cfg.VaultPath = filepath.Join(home, "vault")
	cfg.BatonRepo = repo
	cfg.Roots = []config.Root{{Path: filepath.Join(home, "work"), Profile: "work"}, {Path: filepath.Join(home, "personal"), Profile: "private"}}
	f := &fixture{t: t, home: home, repo: repo}
	f.d = Deps{
		DB: db, Cfg: cfg,
		Vault:  brain.Vault{Root: cfg.VaultPath, LockDir: filepath.Join(home, "locks")},
		Git:    DefaultGit,
		Now:    func() time.Time { return testNow },
		Prices: usage.SeedPrices(),
		Agent: func(context.Context, string, string) (string, error) {
			f.calls++
			return "", errors.New("agent not expected")
		},
	}
	return f
}

func (f *fixture) agentReturns(text string) {
	f.d.Agent = func(_ context.Context, model, prompt string) (string, error) {
		f.calls++
		if model != "opus" || !strings.Contains(prompt, "kit/workflow.md") {
			f.t.Errorf("agent got model %q, prompt without workflow", model)
		}
		return text, nil
	}
}

func agentFixture(t *testing.T) string {
	return "Here is the retro.\n\n```json\n" + readFile(t, filepath.Join("testdata", "agent_out.json")) + "\n```\n"
}

func (f *fixture) loadBacklog() *backlog.Document {
	f.t.Helper()
	doc, err := backlog.OpenStore(f.repo).Load()
	if err != nil {
		f.t.Fatal(err)
	}
	return doc
}

// addProposal adds a D- item whose diff (text) lives at DataDir/proposals.
func (f *fixture) addProposal(title, diff, metric string) string {
	f.t.Helper()
	doc := f.loadBacklog()
	n := doc.NextNum(backlog.KindDecision)
	rel := fmt.Sprintf("proposals/D-%d.diff", n)
	writeFile(f.t, filepath.Join(f.d.Cfg.DataDir, rel), diff)
	it, err := actions.Add(f.d.actions(), BatonProject(f.d), backlog.Item{
		Kind: backlog.KindDecision, Status: backlog.NeedsDecision, Title: title,
		Notes: []backlog.Note{{Key: backlog.KeyDiff, Text: rel}}, Body: []string{"Metric: " + metric},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return it.ID
}

// decide answers id the way the UI/CLI do, with the retro hook.
func (f *fixture) decide(id, answer string) error {
	ad := actions.Deps{DB: f.d.DB, Now: f.d.Now, BeforeDecide: BeforeDecide(f.d)}
	_, err := actions.Decide(ad, BatonProject(f.d), id, answer)
	return err
}

func (f *fixture) applies() []Applied {
	f.t.Helper()
	rows, err := f.d.DB.Query(`SELECT id, target, kind, backup_path, commit_sha FROM applies ORDER BY id`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []Applied
	for rows.Next() {
		var a Applied
		if err := rows.Scan(&a.ID, &a.Target, &a.Kind, &a.BackupPath, &a.CommitSHA); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

func insertUsage(t *testing.T, db *state.DB, key, model string, ts time.Time, in, out, read int64) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO usage (tool, session, msg_key, project_id, model, ts, input, output, cache_read)
		VALUES ('claude', 's-'||?, ?, 'p', ?, ?, ?, ?, ?)`, model, key, model, ts.Unix(), in, out, read)
	if err != nil {
		t.Fatal(err)
	}
}

func insertEvent(t *testing.T, db *state.DB, ts time.Time, kind, project, text string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO events (ts, kind, project_id, text) VALUES (?, ?, ?, ?)`, ts.Unix(), kind, project, text); err != nil {
		t.Fatal(err)
	}
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestComputeMetrics(t *testing.T) {
	f := newFixture(t)
	db := f.d.DB
	day := 24 * time.Hour
	// Current week: opus 1M in + 1M out, sonnet 2M cache read. Previous week: sonnet only.
	insertUsage(t, db, "a", "claude-opus-5-5", testNow.Add(-1*day), 1_000_000, 1_000_000, 0)
	insertUsage(t, db, "b", "claude-sonnet-5-5", testNow.Add(-2*day), 0, 0, 2_000_000)
	insertUsage(t, db, "c", "claude-sonnet-5-5", testNow.Add(-9*day), 1_000_000, 0, 0)
	insertUsage(t, db, "d", "claude-opus-5-5", testNow.Add(-40*day), 1_000_000, 0, 0) // outside all windows

	// A tracked project with three open decisions and one answered.
	proj := filepath.Join(f.home, "work", "alpha")
	writeFile(t, filepath.Join(proj, "BACKLOG.md"), "# Backlog\n\n## Needs decision\n- [ ] D-1 old\n- [ ] D-2 new\n- [ ] D-3 unknown age\n- [ ] D-4 answered  Decision: yes (2026-12-01)\n")
	p := projects.Project{ID: projects.ID(proj), Path: proj, Name: "alpha", Profile: "work"}
	if _, err := projects.Sync(db, []projects.Project{p}); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetTrack(db, p.ID, projects.TrackTracked); err != nil {
		t.Fatal(err)
	}
	insertEvent(t, db, testNow.Add(-10*day), "item_added", p.ID, "D-1 old")
	insertEvent(t, db, testNow.Add(-10*day), "item_added", p.ID, "D-4 answered")
	insertEvent(t, db, testNow.Add(-1*day), "item_added", p.ID, "D-2 new")
	insertEvent(t, db, testNow.Add(-1*day), "item_added", p.ID, "T-1 task")
	insertEvent(t, db, testNow.Add(-1*day), "item_moved", p.ID, "T-1 -> Done")
	insertEvent(t, db, testNow.Add(-2*day), "item_moved", p.ID, "T-2 -> Done")
	insertEvent(t, db, testNow.Add(-2*day), "item_moved", p.ID, "T-3 -> In review")
	insertEvent(t, db, testNow.Add(-8*day), "item_moved", p.ID, "T-4 -> Done")
	// Baton's own backlog: D-1 added 8 days ago is aged too.
	insertEvent(t, db, testNow.Add(-8*day), "item_added", BatonProject(f.d).ID, "D-1 Older proposal")
	for i, ok := range []int{1, 1, 0, 1} {
		if _, err := db.Exec(`INSERT INTO gate_runs (ts, project_id, mode, check_name, ok, blocking, skipped) VALUES (?, ?, 'fast', ?, ?, 0, 0)`,
			testNow.Add(-day).Unix(), p.ID, []string{"gofmt", "vet", "gitleaks", "test"}[i], ok); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO gate_runs (ts, project_id, mode, check_name, ok, blocking, skipped) VALUES (?, ?, 'fast', 'lint', 0, 0, 1)`,
		testNow.Add(-day).Unix(), p.ID); err != nil {
		t.Fatal(err)
	}

	m, err := Compute(db, f.d.Prices, testNow, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	wantCost := 4.0 + 20.0 + 2*0.10 // opus in/out + sonnet cache read
	tests := []struct {
		name      string
		got, want float64
	}{
		{"cost", m.CostUSD, wantCost},
		{"done", float64(m.Done), 2},
		{"created", float64(m.Created), 2},
		{"cost_per_done", m.CostPerDone, wantCost / 2},
		{"opus_share", m.OpusShare, 0.5},
		{"cache_read_ratio", m.CacheReadRatio, 2.0 / 3.0},
		{"avg_context", float64(m.AvgContext), 1_500_000},
		{"gate_fail_rate", m.GateFailRate, 0.25},
		{"aged", float64(m.AgedDecisions), 2},
		{"prev weeks", float64(len(m.Prev)), 4},
		{"prev cost", m.Prev[0].CostUSD, 2},
		{"prev done", float64(m.Prev[0].Done), 1},
		{"prev opus", m.Prev[0].OpusShare, 0},
		{"older week empty", m.Prev[3].CostUSD, 0},
	}
	for _, tc := range tests {
		if !approx(tc.got, tc.want) {
			t.Errorf("%s = %v, want %v", tc.name, tc.got, tc.want)
		}
	}
	if m.GateFailures["gitleaks"] != 1 || len(m.GateFailures) != 1 {
		t.Errorf("gate failures = %v", m.GateFailures)
	}
	if m.Week != "2026-12-13..2026-12-20" {
		t.Errorf("week = %q", m.Week)
	}
	if v, ok := m.Value(MetricCostWeek); !ok || !approx(v, wantCost) {
		t.Errorf("Value(cost_week) = %v %v", v, ok)
	}
}

func TestParseAgentOutput(t *testing.T) {
	fix := readFile(t, filepath.Join("testdata", "agent_out.json"))
	tests := []struct {
		name      string
		text      string
		proposals int
		lessons   int
		wantErr   error
	}{
		{"fenced, 4 proposals keep 3", "Retro:\n```json\n" + fix + "\n```\nbye", 3, 1, nil},
		{"bare JSON", fix, 3, 1, nil},
		{"malformed", "```json\n{\"proposals\": [\n```", 0, 0, errors.New("json")},
		{"no JSON", "I have no proposals this week.", 0, 0, ErrNoJSON},
		{"bad diff dropped", "```json\n{\"proposals\":[{\"title\":\"x\",\"diff\":\"not a diff\",\"metric\":\"cost_week\"},{\"title\":\"\",\"diff\":\"--- a\"}],\"lessons\":[\" \"]}\n```", 0, 0, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := ParseAgentOutput(tc.text)
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("want error, got %+v", out)
				}
				if errors.Is(tc.wantErr, ErrNoJSON) && !errors.Is(err, ErrNoJSON) {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(out.Proposals) != tc.proposals || len(out.Lessons) != tc.lessons {
				t.Fatalf("got %d proposals %d lessons", len(out.Proposals), len(out.Lessons))
			}
			if tc.proposals > 0 && out.Proposals[0].Metric != MetricAvgContext {
				t.Errorf("metric = %q", out.Proposals[0].Metric)
			}
		})
	}
}

func TestRunWritesDecisionItems(t *testing.T) {
	f := newFixture(t)
	f.agentReturns(agentFixture(t))
	r, err := Run(context.Background(), f.d, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if f.calls != 1 || len(r.Added) != 3 || len(r.Skipped) != 0 {
		t.Fatalf("calls %d added %+v skipped %v", f.calls, r.Added, r.Skipped)
	}
	doc := f.loadBacklog()
	for i, a := range r.Added {
		want := fmt.Sprintf("D-%d", i+2)
		if a.ID != want {
			t.Errorf("added %s, want %s", a.ID, want)
		}
		it := doc.Find(a.ID)
		if it == nil || it.Status != backlog.NeedsDecision {
			t.Fatalf("%s not in Needs decision: %+v", a.ID, it)
		}
		if note(*it, backlog.KeyDiff) != "proposals/"+want+".diff" || note(*it, backlog.KeyOptions) != "(a) apply (b) reject" ||
			note(*it, backlog.KeyContext) == "" || bodyValue(*it, "Metric") == "" || bodyValue(*it, "Revert if") == "" {
			t.Errorf("%s notes/body: %+v %v", a.ID, it.Notes, it.Body)
		}
		if got := readFile(t, filepath.Join(f.d.Cfg.DataDir, "proposals", want+".diff")); !strings.HasPrefix(got, "--- ") {
			t.Errorf("diff file %s = %q", want, got)
		}
	}
	report := readFile(t, filepath.Join(f.d.Cfg.DataDir, "retro", "2026-12-20.md"))
	if !strings.Contains(report, "D-2 Shorten the review rule") || !strings.Contains(report, "## Lessons") {
		t.Errorf("report:\n%s", report)
	}
	lessons := readFile(t, filepath.Join(f.home, "vault", "06_Knowledge", "Agent_Coding_Lessons.md"))
	if !strings.Contains(lessons, "## Lessons") || !strings.Contains(lessons, "Sessions over 150k context") ||
		!strings.Contains(lessons, "Long always-loaded rules") || !strings.Contains(lessons, "tags: [baton, agents]") {
		t.Errorf("lessons note:\n%s", lessons)
	}
	logDay := time.Now().Format(time.DateOnly)
	logNote := readFile(t, filepath.Join(f.home, "vault", "08_Log", logDay[:4], logDay+".md"))
	if !strings.Contains(logNote, "baton · retro 2026-12-20: 3 proposals (D-2, D-3, D-4)") {
		t.Errorf("log:\n%s", logNote)
	}
	// A second run appends to the existing lessons note.
	if _, err := Run(context.Background(), f.d, Options{}); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(readFile(t, filepath.Join(f.home, "vault", "06_Knowledge", "Agent_Coding_Lessons.md")), "## Lessons"); n != 1 {
		t.Errorf("lessons sections = %d", n)
	}
}

func TestRunModes(t *testing.T) {
	tests := []struct {
		name       string
		opts       Options
		agent      string
		wantCalls  int
		wantReport bool
		wantErr    bool
	}{
		{"no agent", Options{NoAgent: true}, "", 0, true, false},
		{"dry run", Options{DryRun: true}, "fixture", 1, false, false},
		{"malformed writes nothing", Options{}, "```json\n{oops\n```", 1, false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			switch tc.agent {
			case "fixture":
				f.agentReturns(agentFixture(t))
			case "":
			default:
				f.agentReturns(tc.agent)
			}
			before := readFile(t, filepath.Join(f.repo, "BACKLOG.md"))
			r, err := Run(context.Background(), f.d, tc.opts)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v", err)
			}
			if f.calls != tc.wantCalls {
				t.Errorf("agent calls = %d", f.calls)
			}
			if got := readFile(t, filepath.Join(f.repo, "BACKLOG.md")); got != before {
				t.Errorf("BACKLOG.md changed:\n%s", got)
			}
			_, statErr := os.Stat(filepath.Join(f.d.Cfg.DataDir, "retro", "2026-12-20.md"))
			if (statErr == nil) != tc.wantReport {
				t.Errorf("report exists = %v", statErr == nil)
			}
			if _, err := os.Stat(filepath.Join(f.d.Cfg.DataDir, "proposals")); err == nil {
				t.Errorf("proposals dir written")
			}
			if tc.opts.DryRun && (len(r.Added) != 3 || !strings.Contains(r.Markdown, "(dry run)")) {
				t.Errorf("dry run report: %+v", r.Added)
			}
		})
	}
}

const kitDiff = "--- a/kit/workflow.md\n+++ b/kit/workflow.md\n@@ -3,3 +3,3 @@\n - one\n-- two\n+- two, shorter\n - three\n"

func TestApplyKitCommitsAndFollowup(t *testing.T) {
	f := newFixture(t)
	id := f.addProposal("Shorten workflow", kitDiff, "cost_week (lower is better)")
	if err := f.decide(id, "(a) apply"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(f.repo, "kit", "workflow.md")); got != "# Workflow\n\n- one\n- two, shorter\n- three\n" {
		t.Fatalf("workflow = %q", got)
	}
	msg := run(t, f.repo, "log", "-1", "--format=%B")
	if !strings.HasPrefix(msg, "retro: apply "+id+" Shorten workflow\n") || !strings.Contains(msg, CoAuthor) {
		t.Errorf("commit message %q", msg)
	}
	if files := run(t, f.repo, "show", "--name-only", "--format=", "HEAD"); strings.TrimSpace(files) != "kit/workflow.md" {
		t.Errorf("commit files %q", files)
	}
	as := f.applies()
	if len(as) != 1 || as[0].Kind != KindRepo || as[0].CommitSHA != strings.TrimSpace(run(t, f.repo, "rev-parse", "HEAD")) {
		t.Fatalf("applies = %+v", as)
	}
	var metric string
	var hash string
	if err := f.d.DB.QueryRow(`SELECT metric, post_hash FROM applies`).Scan(&metric, &hash); err != nil {
		t.Fatal(err)
	}
	if h, _ := fileHash(filepath.Join(f.repo, "kit", "workflow.md")); metric != MetricCostWeek || hash != h {
		t.Errorf("metric %q hash %q", metric, hash)
	}
	doc := f.loadBacklog()
	var follow *backlog.Item
	for _, it := range doc.Items() {
		if it.Title == "Check effect of "+id {
			follow = it
		}
	}
	if follow == nil || follow.Status != backlog.Blocked || note(*follow, backlog.KeyBlocked) != "until 2027-01-03" {
		t.Fatalf("follow-up = %+v", follow)
	}
	if it := doc.Find(id); it.Status != backlog.Done || !strings.HasPrefix(note(*it, backlog.KeyDecision), "(a) apply") {
		t.Errorf("decision %+v", it)
	}
	if _, err := Apply(context.Background(), f.d, id); !errors.Is(err, ErrAlreadyApplied) {
		t.Errorf("second apply err = %v", err)
	}

	if err := Revert(context.Background(), f.d, as[0].ID); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(f.repo, "kit", "workflow.md")); got != workflow {
		t.Errorf("after revert = %q", got)
	}
	if subj := run(t, f.repo, "log", "-1", "--format=%s"); !strings.HasPrefix(subj, "Revert \"retro: apply") {
		t.Errorf("revert subject %q", subj)
	}
	if err := Revert(context.Background(), f.d, as[0].ID); !errors.Is(err, ErrReverted) {
		t.Errorf("second revert err = %v", err)
	}
}

// TestApplyAndRevertCommitAsConfiguredIdentity: a repo without its own
// identity (the server) is committed to as [git] of the config; with no
// identity anywhere the apply fails before anything is touched.
func TestApplyAndRevertCommitAsConfiguredIdentity(t *testing.T) {
	setup := func(t *testing.T, cfg config.GitCfg) (*fixture, string) {
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		// Inside a git hook (pre-commit runs make check) git exports the
		// committer's identity; the server has none.
		for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "EMAIL"} {
			t.Setenv(k, "x") // registers the restore
			if err := os.Unsetenv(k); err != nil {
				t.Fatal(err)
			}
		}
		f := newFixture(t)
		run(t, f.repo, "config", "--unset", "user.name")
		run(t, f.repo, "config", "--unset", "user.email")
		f.d.Cfg.Git = cfg
		return f, f.addProposal("Shorten workflow", kitDiff, "cost_week (lower is better)")
	}
	t.Run("configured default", func(t *testing.T) {
		f, id := setup(t, config.GitCfg{Name: "Baton Default", Email: "baton@example.invalid"})
		if err := f.decide(id, "(a) apply"); err != nil {
			t.Fatal(err)
		}
		const want = "Baton Default|baton@example.invalid|Baton Default|baton@example.invalid"
		if got := strings.TrimSpace(run(t, f.repo, "log", "-1", "--format=%an|%ae|%cn|%ce")); got != want {
			t.Fatalf("apply commit identity = %q", got)
		}
		if err := Revert(context.Background(), f.d, f.applies()[0].ID); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(run(t, f.repo, "log", "-1", "--format=%an|%ae|%cn|%ce")); got != want {
			t.Fatalf("revert commit identity = %q", got)
		}
	})
	t.Run("none", func(t *testing.T) {
		f, id := setup(t, config.GitCfg{})
		err := f.decide(id, "(a) apply")
		if !errors.Is(err, gitident.ErrNoIdentity) || !strings.Contains(err.Error(), "[git] name and email") {
			t.Fatalf("decide = %v, want ErrNoIdentity naming the config keys", err)
		}
		if got := readFile(t, filepath.Join(f.repo, "kit", "workflow.md")); got != workflow {
			t.Fatalf("workflow changed: %q", got)
		}
	})
}

func TestApplyExternalBacksUp(t *testing.T) {
	f := newFixture(t)
	target := filepath.Join(f.home, "work", "AGENTS.md")
	writeFile(t, target, "# Old\n\nlong rules\n")
	writeFile(t, filepath.Join(f.repo, "kit", "proposals", "work-AGENTS.md"), "# New\n\nshort rules\n")
	// D-1 style: the new side names the reviewed draft in the repo; the Diff note is repo-relative.
	diff := "--- " + target + "\t2026-12-18 19:43:33\n+++ kit/proposals/work-AGENTS.md\t2026-12-18 20:18:45\n" +
		"@@ -1,3 +1,3 @@\n-# Old\n+# New\n \n-long rules\n+short rules\n"
	writeFile(t, filepath.Join(f.repo, "kit", "proposals", "D-9.diff"), diff)
	it, err := actions.Add(f.d.actions(), BatonProject(f.d), backlog.Item{Kind: backlog.KindDecision, Status: backlog.NeedsDecision,
		Title: "Shrink AGENTS.md", Notes: []backlog.Note{{Key: backlog.KeyDiff, Text: "kit/proposals/D-9.diff"}}})
	if err != nil {
		t.Fatal(err)
	}
	head := run(t, f.repo, "rev-parse", "HEAD")
	if err := f.decide(it.ID, "approve"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, target); got != "# New\n\nshort rules\n" {
		t.Fatalf("target = %q", got)
	}
	as := f.applies()
	if len(as) != 1 || as[0].Kind != KindFile || !strings.HasPrefix(as[0].BackupPath, filepath.Join(f.d.Cfg.DataDir, "backups")+"/") ||
		!strings.HasSuffix(as[0].BackupPath, "-AGENTS.md") {
		t.Fatalf("applies = %+v", as)
	}
	if got := readFile(t, as[0].BackupPath); got != "# Old\n\nlong rules\n" {
		t.Errorf("backup = %q", got)
	}
	if run(t, f.repo, "rev-parse", "HEAD") != head {
		t.Errorf("outside apply must not commit")
	}
	if err := Revert(context.Background(), f.d, as[0].ID); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, target); got != "# Old\n\nlong rules\n" {
		t.Errorf("after revert = %q", got)
	}
}

const twoFileDiff = "--- /dev/null\n+++ HOME/personal/AGENTS.md\n@@ -0,0 +1,2 @@\n+# Private\n+rules\n" +
	"--- /dev/null\n+++ HOME/personal/CLAUDE.md\n@@ -0,0 +1 @@\n+@AGENTS.md\n"

func TestApplyTwoFileDiffCreatesBoth(t *testing.T) {
	f := newFixture(t)
	id := f.addProposal("Add private AGENTS.md", strings.ReplaceAll(twoFileDiff, "HOME", f.home), "opus_share")
	if err := f.decide(id, "(a) create both"); err != nil {
		t.Fatal(err)
	}
	agents := filepath.Join(f.home, "personal", "AGENTS.md")
	claude := filepath.Join(f.home, "personal", "CLAUDE.md")
	if readFile(t, agents) != "# Private\nrules\n" || readFile(t, claude) != "@AGENTS.md\n" {
		t.Fatal("files not created")
	}
	as := f.applies()
	if len(as) != 2 || as[0].Kind != KindCreated || as[1].Kind != KindCreated || as[0].BackupPath != "" {
		t.Fatalf("applies = %+v", as)
	}
	if err := Revert(context.Background(), f.d, as[1].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(claude); !os.IsNotExist(err) {
		t.Errorf("CLAUDE.md not removed: %v", err)
	}
	if _, err := os.Stat(agents); err != nil {
		t.Errorf("AGENTS.md must stay: %v", err)
	}
}

func TestRevertRefusesChangedFile(t *testing.T) {
	tests := []struct {
		name string
		diff string
		edit string // file to change after apply, relative to HOME
	}{
		{"created", twoFileDiff, "personal/AGENTS.md"},
		{"repo", kitDiff, "personal/baton/kit/workflow.md"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			id := f.addProposal("x", strings.ReplaceAll(tc.diff, "HOME", f.home), "cost_week")
			if err := f.decide(id, "(a)"); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(f.home, tc.edit)
			writeFile(t, p, "edited by the owner\n")
			err := Revert(context.Background(), f.d, f.applies()[0].ID)
			if !errors.Is(err, ErrChangedSince) {
				t.Fatalf("err = %v", err)
			}
			if readFile(t, p) != "edited by the owner\n" {
				t.Error("file touched")
			}
		})
	}
}

func TestApplyRefusals(t *testing.T) {
	tests := []struct {
		name, diff, wantErr string
	}{
		{"outside allowlist", "--- /dev/null\n+++ HOME/.ssh/authorized_keys\n@@ -0,0 +1 @@\n+key\n", "outside the kit"},
		{"git dir", "--- /dev/null\n+++ .git/hooks/post-commit\n@@ -0,0 +1 @@\n+x\n", "inside .git"},
		{"git dir other case", "--- /dev/null\n+++ .GIT/hooks/pre-commit\n@@ -0,0 +1 @@\n+x\n", "inside .git"},
		{"nested git dir", "--- /dev/null\n+++ kit/.Git/config\n@@ -0,0 +1 @@\n+x\n", "inside .git"},
		{"delete", "--- a/kit/workflow.md\n+++ /dev/null\n@@ -1,5 +0,0 @@\n-# Workflow\n-\n-- one\n-- two\n-- three\n", "not supported"},
		{"stale context", "--- a/kit/workflow.md\n+++ b/kit/workflow.md\n@@ -3,1 +3,1 @@\n-- zero\n+- one\n", "does not apply"},
		{"second file bad, first not written", "--- /dev/null\n+++ HOME/work/AGENTS.md\n@@ -0,0 +1 @@\n+x\n--- /dev/null\n+++ /etc/x\n@@ -0,0 +1 @@\n+y\n", "outside the kit"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			id := f.addProposal("bad", strings.ReplaceAll(tc.diff, "HOME", f.home), "cost_week")
			if err := f.decide(id, "(a) apply"); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if n := len(f.applies()); n != 0 {
				t.Errorf("applies = %d", n)
			}
			if it := f.loadBacklog().Find(id); it.Status != backlog.NeedsDecision {
				t.Errorf("failed apply must leave %s open, status %v", id, it.Status)
			}
			if readFile(t, filepath.Join(f.repo, "kit", "workflow.md")) != workflow {
				t.Error("workflow changed")
			}
			if _, err := os.Stat(filepath.Join(f.home, "work", "AGENTS.md")); err == nil {
				t.Error("first file written")
			}
		})
	}
}

func TestApplyRefusesDirtyRepoFile(t *testing.T) {
	f := newFixture(t)
	writeFile(t, filepath.Join(f.repo, "kit", "workflow.md"), workflow+"- uncommitted\n")
	id := f.addProposal("x", kitDiff, "cost_week")
	if _, err := Apply(context.Background(), f.d, id); err == nil || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("err = %v", err)
	}
}

func TestOnDecideIgnoresOtherProjects(t *testing.T) {
	f := newFixture(t)
	id := f.addProposal("x", kitDiff, "cost_week")
	other := projects.Project{ID: "other", Path: filepath.Join(f.home, "work", "alpha")}
	withDiff := backlog.Item{ID: id, Kind: backlog.KindDecision, Notes: []backlog.Note{{Key: backlog.KeyDiff, Text: "proposals/D-2.diff"}}}
	noDiff := backlog.Item{ID: id, Kind: backlog.KindDecision}
	tests := []struct {
		name   string
		p      projects.Project
		it     backlog.Item
		answer string
	}{
		{"other project", other, withDiff, "(a) apply"},
		{"rejected", BatonProject(f.d), withDiff, "(b) reject"},
		{"apply later", BatonProject(f.d), withDiff, "applying later"},
		{"no diff", BatonProject(f.d), noDiff, "(a)"},
	}
	hook := BeforeDecide(f.d)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := hook(tc.p, tc.it, tc.answer); err != nil {
				t.Fatal(err)
			}
			if n := len(f.applies()); n != 0 {
				t.Fatalf("applied %d", n)
			}
		})
	}
	if err := hook(BatonProject(f.d), withDiff, " APPLY "); err != nil {
		t.Fatal(err)
	}
	if n := len(f.applies()); n != 1 {
		t.Fatalf("APPLY: applies = %d", n)
	}
}

func TestFollowups(t *testing.T) {
	tests := []struct {
		name      string
		laterCost int64 // opus input tokens in the 7 days before the check
		worse     bool
	}{
		{"worse proposes revert", 2_000_000, true},
		{"same closes follow-up", 1_000_000, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			insertUsage(t, f.d.DB, "base", "claude-opus-5-5", testNow.Add(-time.Hour), 1_000_000, 0, 0) // baseline 4 USD
			id := f.addProposal("x", kitDiff, "cost_week")
			if err := f.decide(id, "(a) apply"); err != nil {
				t.Fatal(err)
			}
			if got, err := Followups(context.Background(), f.d); err != nil || len(got) != 0 {
				t.Fatalf("too early: %+v %v", got, err)
			}
			later := testNow.AddDate(0, 0, 15)
			f.d.Now = func() time.Time { return later }
			insertUsage(t, f.d.DB, "later", "claude-opus-5-5", later.Add(-time.Hour), tc.laterCost, 0, 0)
			got, err := Followups(context.Background(), f.d)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0].Worse != tc.worse || !approx(got[0].Baseline, 4) || got[0].ClosedFollowup == "" {
				t.Fatalf("followups = %+v", got)
			}
			doc := f.loadBacklog()
			if it := doc.Find(got[0].ClosedFollowup); it.Status != backlog.Done || !strings.Contains(note(*it, backlog.KeyEvidence), "cost_week 4 ->") {
				t.Errorf("follow-up item %+v", it)
			}
			if tc.worse {
				it := doc.Find(got[0].RevertDecision)
				if it == nil || it.Title != "Revert "+id+"?" || it.Status != backlog.NeedsDecision ||
					!strings.Contains(note(*it, backlog.KeyOptions), "baton revert 1") {
					t.Errorf("revert decision %+v", it)
				}
			} else if got[0].RevertDecision != "" {
				t.Errorf("unexpected revert decision")
			}
			if again, err := Followups(context.Background(), f.d); err != nil || len(again) != 0 {
				t.Errorf("second run: %+v %v", again, err)
			}
		})
	}
}

func TestBuildPromptSize(t *testing.T) {
	cfg := config.Config{BatonRepo: filepath.Join("..", "..")}
	kit, err := LoadKit(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := kit["kit/workflow.md"]; !ok {
		t.Fatalf("kit/workflow.md not loaded: %v", sortedKeys(kit))
	}
	for k := range kit {
		if strings.HasPrefix(k, "kit/proposals/") || strings.HasSuffix(k, "_test.go") {
			t.Errorf("unexpected kit file %s", k)
		}
	}
	kit["/Users/x/work/AGENTS.md"] = strings.Repeat("word ", 2307)
	w := WeekMetrics{Week: "2026-12-13..2026-12-20", CostUSD: 1234.56, CostPerDone: 41.15, Done: 30, Created: 42,
		OpusShare: 0.87, CacheReadRatio: 0.93, AvgContext: 182_345, Turns: 15_678, GateFailRate: 0.12}
	m := Metrics{WeekMetrics: w, AgedDecisions: 4, GateFailures: map[string]int{"gitleaks": 2, "test": 11, "lint": 7}}
	for range 4 {
		m.Prev = append(m.Prev, w)
	}
	var top []usage.SessionCost
	for i := range 7 {
		top = append(top, usage.SessionCost{Tool: "claude", Session: strings.Repeat("s", 36), Project: "secret-project",
			Model: "claude-opus-5-5", USD: 123.45 - float64(i), Turns: 512, AvgContext: 150_000, MaxContext: 400_000})
	}
	p := BuildPrompt(m, top, kit)
	t.Logf("prompt: %d chars, %d kit files", len(p), len(kit))
	if len(p) >= 6000 {
		t.Errorf("prompt is %d chars", len(p))
	}
	for _, want := range []string{"cost_per_done", "gate_fail_rate", strings.TrimSpace(kit["kit/workflow.md"])[:40], "(2307)", "gitleaks=2", "```json"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(p, "secret-project") || strings.Count(p, "| claude | claude-opus-5-5 |") != 5 {
		t.Errorf("top sessions must be numbers only, 5 rows:\n%s", p)
	}
}

func TestParseDiff(t *testing.T) {
	tests := []struct {
		name    string
		diff    string
		files   [][2]string
		wantErr bool
	}{
		{"git prefixes", kitDiff, [][2]string{{"kit/workflow.md", "kit/workflow.md"}}, false},
		{"timestamps and dashes in hunk", "--- x.md\t2026\n+++ x.md\t2027\n@@ -1,2 +1,1 @@\n--- not a header\n keep\n", [][2]string{{"x.md", "x.md"}}, false},
		{"two files", "--- /dev/null\n+++ /a/A.md\n@@ -0,0 +1 @@\n+a\ndiff --git x y\n--- /dev/null\n+++ /a/B.md\n@@ -0,0 +1 @@\n+b\n", [][2]string{{"", "/a/A.md"}, {"", "/a/B.md"}}, false},
		{"no newline marker", "--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n\\ No newline at end of file\n+b\n\\ No newline at end of file\n", [][2]string{{"x", "x"}}, false},
		{"short hunk", "--- a/x\n+++ b/x\n@@ -1,3 +1,3 @@\n a\n", nil, true},
		{"no headers", "just text", nil, true},
		{"no hunks", "--- a/x\n+++ b/x\n", nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fps, err := ParseDiff(tc.diff)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v", err)
			}
			if len(fps) != len(tc.files) {
				t.Fatalf("files = %+v", fps)
			}
			for i, fp := range fps {
				if fp.Old != tc.files[i][0] || fp.New != tc.files[i][1] {
					t.Errorf("file %d = %q -> %q", i, fp.Old, fp.New)
				}
			}
		})
	}
}

func TestSeededProposalsResolve(t *testing.T) {
	// Seeded D-1/D-2 diffs (an installation's own, absent in a fresh clone)
	// must parse and resolve, with the roots their headers name.
	cfg := config.Default()
	cfg.BatonRepo, _ = filepath.Abs(filepath.Join("..", ".."))
	for _, tc := range []struct {
		file  string
		modes []string
	}{
		{"D-1.diff", []string{modeReplace}},
		{"D-2.diff", []string{modeCreate, modeCreate}},
	} {
		b, err := os.ReadFile(filepath.Join(cfg.BatonRepo, "kit", "proposals", tc.file))
		if err != nil {
			t.Skipf("no %s: %v", tc.file, err)
		}
		fps, err := ParseDiff(string(b))
		if err != nil {
			t.Fatalf("%s: %v", tc.file, err)
		}
		if len(fps) != len(tc.modes) {
			t.Fatalf("%s: %d files", tc.file, len(fps))
		}
		cfg.Roots = nil
		for _, fp := range fps {
			target := fp.Old
			if target == "" {
				target = fp.New
			}
			cfg.Roots = append(cfg.Roots, config.Root{Path: filepath.Dir(config.Expand(target)), Profile: "work"})
		}
		for i, fp := range fps {
			tg, err := resolve(cfg, fp)
			if err != nil {
				t.Fatalf("%s: %v", tc.file, err)
			}
			if tg.Mode != tc.modes[i] || tg.InRepo {
				t.Errorf("%s file %d: mode %s inRepo %v", tc.file, i, tg.Mode, tg.InRepo)
			}
		}
	}
}

func TestRunSkipsInvalidAndSurvivesBrainError(t *testing.T) {
	f := newFixture(t)
	f.d.Vault.Root = filepath.Join(f.home, "no-vault")
	f.agentReturns("```json\n" + `{"proposals":[
		{"title":"bad metric","diff":"--- a/kit/workflow.md\n+++ b/kit/workflow.md\n@@ -1 +1 @@\n-# Workflow\n+# W\n","metric":"happiness"},
		{"title":"bad target","diff":"--- /dev/null\n+++ /etc/motd\n@@ -0,0 +1 @@\n+hi\n","metric":"cost_week"}],
		"lessons":["keep it short"]}` + "\n```")
	r, err := Run(context.Background(), f.d, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Added) != 0 || len(r.Skipped) != 2 || r.BrainErr == nil || r.Path == "" {
		t.Fatalf("report: added %v skipped %v brainErr %v path %q", r.Added, r.Skipped, r.BrainErr, r.Path)
	}
	if !strings.Contains(r.Skipped[0], "happiness") || !strings.Contains(r.Skipped[1], "outside the kit") {
		t.Errorf("skipped = %v", r.Skipped)
	}
}

func TestNameSessions(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	p := projects.Project{ID: "abc123", Path: "/x/alpha", Name: "alpha", Profile: "private"}
	if _, err := projects.Sync(db, []projects.Project{p}); err != nil {
		t.Fatal(err)
	}
	top := []usage.SessionCost{{Project: "abc123"}, {Project: usage.Unassigned}}
	nameSessions(db, top)
	if top[0].Project != "alpha" || top[1].Project != usage.Unassigned {
		t.Fatalf("got %+v", top)
	}
}
