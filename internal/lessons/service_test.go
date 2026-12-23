package lessons

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/projects"
	"baton/internal/retro"
	"baton/internal/settings"
	"baton/internal/state"
	"baton/internal/usage"
)

const (
	plainLesson = `{"lessons":["Run the migration test before the full suite."],"skill":null}`
	withSkill   = `{"lessons":["Run the migration test before the full suite."],"skill":{"name":"sqlite-locks",` +
		`"description":"Use when a test hangs on the state database.","body":"# SQLite locks\n\n1. Close the rows first.","why":"Two runs hung."}}`
)

type fakeReader struct {
	text  string
	err   error
	state string
	why   string
	infra string
	jobs  []dispatch.RoutineJob
}

func (f *fakeReader) RunRoutine(_ context.Context, job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
	f.jobs = append(f.jobs, job)
	if f.err != nil {
		return dispatch.RoutineResult{}, f.err
	}
	st := f.state
	if st == "" {
		st = dispatch.StateDone
	}
	return dispatch.RoutineResult{Run: dispatch.Run{ID: "r-reader", State: st, Reason: f.why, USD: 0.1}, Text: f.text, Infra: f.infra}, nil
}

type fixture struct {
	t          *testing.T
	db         *state.DB
	svc        *Service
	rd         *fakeReader
	p          projects.Project
	baton      string
	start, tip string
	now        time.Time
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	args = append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)
	out, err := exec.Command("git", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	db, err := state.Open(filepath.Join(dir, "data", "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo, baton := filepath.Join(dir, "alpha"), filepath.Join(dir, "baton")
	write(t, filepath.Join(repo, "BACKLOG.md"), "# Backlog\n\n## Ready\n\n## In review\n- [ ] T-1 Fix the hang @agent size:s\n  It hangs in CI.\n\n## Done\n")
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "init")
	f := &fixture{t: t, db: db, baton: baton, rd: &fakeReader{text: plainLesson}, now: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)}
	f.start = git(t, repo, "rev-parse", "HEAD")
	write(t, filepath.Join(repo, "fix.go"), "package alpha // closes the rows\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "work")
	f.tip = git(t, repo, "rev-parse", "HEAD")
	write(t, filepath.Join(baton, "BACKLOG.md"), "# Backlog\n\n## Needs decision\n\n## Ready\n\n## Done\n")
	write(t, filepath.Join(baton, "kit", "skills", "learned-known", "SKILL.md"), "---\nname: learned-known\ndescription: Use when known.\n---\n")
	f.p = projects.Project{ID: projects.ID(repo), Path: repo, Name: "alpha", Profile: "private", Git: true, Track: projects.TrackTracked}
	f.sync()
	cfg := config.Default()
	cfg.Role, cfg.DataDir, cfg.BatonRepo = config.RoleServer, filepath.Join(dir, "data"), baton
	cfg.WorkProfileName, cfg.RestrictedTerms = "yonder", []string{"yonder"}
	v := brain.Vault{Root: filepath.Join(dir, "vault"), LockDir: filepath.Join(dir, "locks")}
	write(t, filepath.Join(v.Root, filepath.FromSlash(retro.LessonsNote)), "# Lessons\n\n## Lessons\n\n- 2026-12-01: An old lesson.\n")
	now := func() time.Time { return f.now }
	// the reading has been on for long, so the runs of the tests are not from before it
	if err := settings.Set(db, keySince, strconv.FormatInt(f.now.Add(-2*Window).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	f.svc = &Service{Reader: f.rd, Retro: retro.Deps{DB: db, Cfg: cfg, Vault: v, Now: now, Prices: usage.SeedPrices()},
		Secrets: func() ([]string, error) { return []string{"hunter2-hunter2"}, nil }}
	return f
}

func (f *fixture) sync() {
	f.t.Helper()
	if _, err := projects.Sync(f.db, []projects.Project{f.p}); err != nil {
		f.t.Fatal(err)
	}
	if err := projects.SetTrack(f.db, f.p.ID, projects.TrackTracked); err != nil {
		f.t.Fatal(err)
	}
}

// run stores a finished run of item, ended ago before now; set changes columns of its row.
func (f *fixture) run(id, item, st string, ago time.Duration, set ...string) {
	f.t.Helper()
	at := f.now.Add(-ago).Unix()
	gated := ""
	if st == dispatch.StateReview || st == dispatch.StateMerged {
		gated = f.tip
	}
	if _, err := f.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, ended, summary, start_sha, gated_sha)
		VALUES (?, ?, ?, 'claude', 'm', 's', 'b', 'main', '', ?, ?, ?, 'Closed the rows; password=hunter2-hunter2', ?, ?)`, id, f.p.ID, item, st, at-60, at, f.start, gated); err != nil {
		f.t.Fatal(err)
	}
	for _, s := range set {
		if _, err := f.db.Exec(`UPDATE runs SET `+s+` WHERE id = ?`, id); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) tick() { f.svc.Tick(context.Background()) }

func (f *fixture) proposals() []backlog.Item {
	f.t.Helper()
	doc, err := backlog.OpenStore(f.baton).Load()
	if err != nil {
		f.t.Fatal(err)
	}
	var out []backlog.Item
	for _, it := range doc.Items() {
		out = append(out, *it)
	}
	return out
}

func TestAFinishedRunBecomesProposals(t *testing.T) {
	f := newFixture(t)
	f.rd.text = "```json\n" + withSkill + "\n```"
	f.run("r-1", "T-1", dispatch.StateFailed, 2*time.Hour, `reason = 'gates failed'`, `gates = 'fail go test: timeout'`)
	f.run("r-2", "T-1", dispatch.StateReview, time.Hour)
	f.tick()
	if len(f.rd.jobs) != 1 {
		t.Fatalf("%d reader runs, want 1 (the first attempt is history of the second)", len(f.rd.jobs))
	}
	job := f.rd.jobs[0]
	if !job.NoTools || !job.NoProfile || job.ItemID != "R-lessons-T-1" || job.ProjectID != f.p.ID || job.Size != "s" {
		t.Errorf("job = %+v", job)
	}
	for _, want := range []string{"Fix the hang", "It hangs in CI.", "gates failed", "fail go test: timeout", "closes the rows", "An old lesson.", "learned-known"} {
		if !strings.Contains(job.Prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(job.Prompt, "hunter2") {
		t.Error("a known secret reached the prompt")
	}
	got := f.proposals()
	if len(got) != 2 {
		t.Fatalf("proposals = %+v", got)
	}
	for _, it := range got {
		if it.Kind != backlog.KindDecision || it.Status != backlog.NeedsDecision {
			t.Errorf("%s is %v %v, want an open decision", it.ID, it.Kind, it.Status)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(f.svc.Retro.Vault.Root, filepath.FromSlash(retro.LessonsNote))); strings.Contains(string(b), "migration") {
		t.Error("the vault was written without an approval")
	}
	if _, err := os.Stat(filepath.Join(f.baton, "kit", "skills", "learned-sqlite-locks")); err == nil {
		t.Error("the kit was written without an approval")
	}
	f.tick()
	if len(f.rd.jobs) != 1 || len(f.proposals()) != 2 {
		t.Error("the run was read twice")
	}
}

func TestRunsThatAreNotRead(t *testing.T) {
	for name, set := range map[string]func(f *fixture){
		"still running":        func(f *fixture) { f.run("r-1", "T-1", dispatch.StateRunning, 0) },
		"a routine's run":      func(f *fixture) { f.run("r-1", "R-4", dispatch.StateMerged, time.Hour) },
		"stopped by the owner": func(f *fixture) { f.run("r-1", "T-1", dispatch.StateFailed, time.Hour, `cause = 'stopped'`) },
		"requeued":             func(f *fixture) { f.run("r-1", "T-1", dispatch.StateFailed, time.Hour, `cause = 'requeued'`) },
		"retried": func(f *fixture) {
			f.run("r-1", "T-1", dispatch.StateFailed, time.Hour, `reason = 'api (retried automatically)'`)
		},
		"too old": func(f *fixture) { f.run("r-1", "T-1", dispatch.StateReview, Window+time.Hour) },
		"the item runs again": func(f *fixture) {
			f.run("r-1", "T-1", dispatch.StateFailed, time.Hour)
			f.run("r-2", "T-1", dispatch.StateRunning, 0)
		},
		"a work project": func(f *fixture) {
			f.p.Profile = "yonder"
			f.sync()
			f.run("r-1", "T-1", dispatch.StateReview, time.Hour)
		},
		"switched off": func(f *fixture) {
			f.svc.Retro.Cfg.Dispatch.Lessons = false
			f.run("r-1", "T-1", dispatch.StateReview, time.Hour)
		},
		"not the server": func(f *fixture) {
			f.svc.Retro.Cfg.Role = config.RoleLocal
			f.run("r-1", "T-1", dispatch.StateReview, time.Hour)
		},
		"no baton repo": func(f *fixture) {
			f.svc.Retro.Cfg.BatonRepo = filepath.Join(f.baton, "gone")
			f.run("r-1", "T-1", dispatch.StateReview, time.Hour)
		},
		"unreadable secrets": func(f *fixture) {
			f.svc.Secrets = func() ([]string, error) { return nil, errors.New("locked") }
			f.run("r-1", "T-1", dispatch.StateReview, time.Hour)
		},
		"enough open proposals": func(f *fixture) {
			for i := range MaxOpen {
				if _, err := retro.FileLessons(f.svc.Retro, fmt.Sprintf("r-%d", i+10), fmt.Sprintf("alpha T-%d", i+10), []string{"x"}); err != nil {
					f.t.Fatal(err)
				}
			}
			f.run("r-1", "T-1", dispatch.StateReview, time.Hour)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			set(f)
			f.tick()
			if len(f.rd.jobs) != 0 {
				t.Errorf("read: %+v", f.rd.jobs)
			}
		})
	}
}

func TestReaderOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		set   func(*fakeReader)
		again bool // the run is read again at the next tick
	}{
		{"no slot", func(r *fakeReader) { r.err = dispatch.ErrBusy }, true},
		{"not now", func(r *fakeReader) { r.err = fmt.Errorf("%w: budget", dispatch.ErrNotNow) }, true},
		{"interrupted", func(r *fakeReader) { r.state, r.why = dispatch.StateFailed, dispatch.ReasonInterrupted }, true},
		{"failed", func(r *fakeReader) { r.state, r.why = dispatch.StateFailed, "cap" }, false},
		{"no JSON", func(r *fakeReader) { r.text = "I learned a lot." }, false},
		{"nothing learned", func(r *fakeReader) { r.text = `{"lessons":[],"skill":null}` }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tc.set(f.rd)
			f.run("r-1", "T-1", dispatch.StateReview, time.Hour)
			f.tick()
			f.tick()
			want := 1
			if tc.again {
				want = 2
			}
			if len(f.rd.jobs) != want || len(f.proposals()) != 0 {
				t.Errorf("%d reader runs, want %d; proposals %+v", len(f.rd.jobs), want, f.proposals())
			}
		})
	}
}

func TestAFailedRunGivesNoSkillAndNoDiff(t *testing.T) {
	f := newFixture(t)
	f.rd.text = withSkill
	f.run("r-1", "T-1", dispatch.StateFailed, time.Hour, `reason = 'gates failed'`)
	f.tick()
	if got := f.proposals(); len(got) != 1 || !strings.HasPrefix(got[0].Title, "Add lessons") {
		t.Errorf("a problem that was not solved gives lessons only: %+v", got)
	}
	if strings.Contains(f.rd.jobs[0].Prompt, "closes the rows") {
		t.Error("the diff of a run whose secret scan did not pass went to the model")
	}
}

// Like the agents' brain tools, the prompt carries nothing of the vault that names restricted work.
func TestRestrictedLinesOfTheNoteStayOut(t *testing.T) {
	f := newFixture(t)
	write(t, filepath.Join(f.svc.Retro.Vault.Root, filepath.FromSlash(retro.LessonsNote)), "# Lessons\n\n## Lessons\n\n- An old lesson.\n- What Yonder does.\n")
	f.run("r-1", "T-1", dispatch.StateReview, time.Hour)
	f.tick()
	if p := f.rd.jobs[0].Prompt; strings.Contains(p, "Yonder") || !strings.Contains(p, "An old lesson.") {
		t.Error("the prompt must carry the note without its restricted lines")
	}
}

// A secret that a limit would cut in half is masked before the cut: half of one is not recognised.
func TestSecretsAreMaskedBeforeTheCut(t *testing.T) {
	f := newFixture(t)
	f.run("r-1", "T-1", dispatch.StateFailed, 2*time.Hour)
	for at := maxSummary/3 - 14; at < maxSummary/3; at++ {
		if _, err := f.db.Exec(`UPDATE runs SET summary = ? WHERE id = 'r-1'`, strings.Repeat("x", at)+" hunter2-hunter2"); err != nil {
			t.Fatal(err)
		}
		f.run(fmt.Sprintf("r-%d", at), "T-1", dispatch.StateReview, time.Hour)
		f.tick()
		if last := f.rd.jobs[len(f.rd.jobs)-1].Prompt; strings.Contains(last, " hunt") {
			t.Fatalf("part of a secret at %d reached the prompt", at)
		}
		if _, err := f.db.Exec(`DELETE FROM runs WHERE id != 'r-1'`); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWhatWasProposedBeforeIsNotProposedAgain(t *testing.T) {
	f := newFixture(t)
	f.rd.text = withSkill
	f.run("r-1", "T-1", dispatch.StateReview, 2*time.Hour)
	f.run("r-2", "T-2", dispatch.StateReview, time.Hour)
	f.tick()
	if len(f.rd.jobs) != 2 || len(f.proposals()) != 2 {
		t.Fatalf("%d reader runs, proposals %+v", len(f.rd.jobs), f.proposals())
	}
	if !strings.Contains(f.rd.jobs[1].Prompt, "Run the migration test before the full suite.") {
		t.Error("the second reader does not know what was already proposed")
	}
}

func TestClean(t *testing.T) {
	skill := func(name, desc, body string) *skillAnswer {
		return &skillAnswer{Name: name, Description: desc, Body: body, Why: "w"}
	}
	long := strings.Repeat("word ", maxSkillWords+1)
	for _, tc := range []struct {
		name  string
		in    answer
		n     int
		skill bool
	}{
		{"good", answer{Lessons: []string{"a", "b"}, Skill: skill("x-y", "Use when x.", "# X")}, 2, true},
		{"prefix kept once", answer{Skill: skill("learned-x", "Use when x.", "# X")}, 0, true},
		{"too many and empty lessons", answer{Lessons: []string{"", "a", "b", "c", "d"}}, maxLessons, false},
		{"restricted term", answer{Lessons: []string{"At Yonder we"}, Skill: skill("x", "Use when x.", "For yonder")}, 0, false},
		{"secret", answer{Lessons: []string{"set hunter2-hunter2"}, Skill: skill("x", "Use when x.", "token=abcdefghijkl")}, 0, false},
		{"bad name", answer{Skill: skill("../x", "Use when x.", "# X")}, 0, false},
		{"existing name", answer{Skill: skill("known", "Use when x.", "# X")}, 0, false},
		{"description", answer{Skill: skill("x", "When x.", "# X")}, 0, false},
		{"ends in a colon", answer{Skill: skill("x", "Use when a test hangs:", "# X")}, 0, false},
		{"yaml comment", answer{Skill: skill("x", "Use for issue #3.", "# X")}, 0, false},
		{"no body", answer{Skill: skill("x", "Use when x.", " \n")}, 0, false},
		{"long body", answer{Skill: skill("x", "Use when x.", long)}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ls, sk := f.svc.clean(tc.in, []string{"hunter2-hunter2"}, nil)
			if len(ls) != tc.n || (sk != nil) != tc.skill {
				t.Fatalf("lessons %q skill %+v", ls, sk)
			}
			if sk != nil && (!strings.HasPrefix(sk.Name, retro.SkillPrefix) || strings.Contains(sk.Name, "learned-learned")) {
				t.Errorf("name = %s", sk.Name)
			}
		})
	}
}

func (f *fixture) runs(n int) {
	f.t.Helper()
	for i := range n {
		f.run(fmt.Sprintf("r-%d", i), fmt.Sprintf("T-%d", i+1), dispatch.StateReview, time.Hour-time.Duration(i)*time.Minute)
	}
}

func (f *fixture) later(d time.Duration) {
	f.now = f.now.Add(d)
	f.tick()
}

func (f *fixture) outcomes() map[string]int {
	f.t.Helper()
	m := map[string]int{}
	out, err := ids(f.db, `SELECT outcome FROM run_lessons`)
	if err != nil {
		f.t.Fatal(err)
	}
	for _, o := range out {
		m[o]++
	}
	return m
}

func (f *fixture) exec(q string) {
	f.t.Helper()
	if _, err := f.db.Exec(q); err != nil {
		f.t.Fatal(err)
	}
}

// A reader that cannot start (a restarting runner) loses no run; one that never can is given up.
func TestAReaderThatCannotStart(t *testing.T) {
	f := newFixture(t)
	f.runs(4)
	f.rd.err = errors.New("runner: connection refused")
	f.tick()
	f.tick()
	if len(f.rd.jobs) != 1 || f.outcomes()[OutcomeFailed] != 0 {
		t.Fatalf("%d reader runs, %v", len(f.rd.jobs), f.outcomes())
	}
	f.rd.err = nil
	f.later(retryDelay)
	if len(f.rd.jobs) != 5 || f.outcomes()[OutcomeFailed] != 0 {
		t.Fatalf("after the runner is back: %d reader runs, %v", len(f.rd.jobs), f.outcomes())
	}

	f = newFixture(t)
	f.runs(1)
	f.rd.err = errors.New("dispatch: the runner does not offer runs without tools")
	for range 6 {
		f.later(retryDelay)
	}
	if len(f.rd.jobs) != maxTries || f.outcomes()[OutcomeFailed] != 1 {
		t.Fatalf("%d reader runs, %v", len(f.rd.jobs), f.outcomes())
	}
}

func TestAFailedReaderRunEndsTheTick(t *testing.T) {
	f := newFixture(t)
	f.runs(4)
	f.rd.state, f.rd.why = dispatch.StateFailed, "cap"
	f.tick()
	if len(f.rd.jobs) != 1 {
		t.Fatalf("%d reader runs in one tick", len(f.rd.jobs))
	}

	f = newFixture(t)
	f.runs(2)
	f.rd.state, f.rd.why, f.rd.infra = dispatch.StateFailed, "API error 529", dispatch.TransientRateLimit
	f.tick()
	f.later(retryDelay - time.Minute)
	if len(f.rd.jobs) != 1 {
		t.Fatalf("%d reader runs before the delay is over", len(f.rd.jobs))
	}
	f.later(time.Minute)
	f.later(retryDelay)
	if len(f.rd.jobs) != maxTries || f.outcomes()[OutcomeFailed] != 1 {
		t.Fatalf("%d reader runs, %v", len(f.rd.jobs), f.outcomes())
	}
	f.rd.state, f.rd.why, f.rd.infra = "", "", ""
	f.tick()
	if len(f.rd.jobs) != maxTries+1 || f.rd.jobs[maxTries].ItemID != "R-lessons-T-2" {
		t.Fatalf("the next run was not read: %d", len(f.rd.jobs))
	}
}

// What is only refused for now costs no try.
func TestNotNowCostsNoTry(t *testing.T) {
	f := newFixture(t)
	f.runs(1)
	f.rd.err = dispatch.ErrNotNow
	for range maxTries + 2 {
		f.tick()
	}
	f.rd.err = nil
	f.tick()
	if f.outcomes()[OutcomeProposed] != 1 {
		t.Fatalf("%d reader runs, %v", len(f.rd.jobs), f.outcomes())
	}
}

func TestARunIsClaimedBeforeItIsPaidFor(t *testing.T) {
	f := newFixture(t)
	f.runs(1)
	f.exec(`CREATE TRIGGER no BEFORE INSERT ON run_lessons BEGIN SELECT RAISE(ABORT, 'disk'); END`)
	f.tick()
	f.tick()
	if len(f.rd.jobs) != 0 {
		t.Fatalf("%d reader runs without a claim", len(f.rd.jobs))
	}
}

// A claim left by a stopped server is read again, a bounded number of times.
func TestAStaleClaim(t *testing.T) {
	f := newFixture(t)
	f.runs(1)
	if _, err := claim(f.db, "r-0", f.now); err != nil {
		t.Fatal(err)
	}
	f.tick()
	if len(f.rd.jobs) != 1 || f.outcomes()[OutcomeProposed] != 1 {
		t.Fatalf("%d reader runs, %v", len(f.rd.jobs), f.outcomes())
	}

	f = newFixture(t)
	f.runs(1)
	for range maxTries {
		if _, err := claim(f.db, "r-0", f.now); err != nil {
			t.Fatal(err)
		}
	}
	f.tick()
	if len(f.rd.jobs) != 0 || f.outcomes()[OutcomeFailed] != 1 {
		t.Fatalf("%d reader runs, %v", len(f.rd.jobs), f.outcomes())
	}
}

// Stopped between the filing and the save, the run is not read or filed again.
func TestAnInterruptedFilingIsNotFiledTwice(t *testing.T) {
	for name, when := range map[string]string{
		"after the ids were noted": `new.outcome != 'claimed'`,
		"before any id was noted":  `new.outcome != 'claimed' OR new.lessons_ref != ''`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.rd.text = withSkill
			f.runs(1)
			f.exec(`CREATE TRIGGER no BEFORE UPDATE ON run_lessons WHEN ` + when + ` BEGIN SELECT RAISE(ABORT, 'disk'); END`)
			f.tick()
			f.tick()
			f.exec(`DROP TRIGGER no`)
			f.tick()
			if len(f.rd.jobs) != 1 || len(f.proposals()) != 2 || f.outcomes()[OutcomeProposed] != 1 {
				t.Fatalf("%d reader runs, %d proposals, %v", len(f.rd.jobs), len(f.proposals()), f.outcomes())
			}
		})
	}
}

func TestRunsFromBeforeTheReadingWasOnStayUnread(t *testing.T) {
	f := newFixture(t)
	f.exec(`DELETE FROM settings WHERE key = 'lessons_since'`)
	f.run("r-1", "T-1", dispatch.StateReview, time.Hour)
	f.tick()
	if len(f.rd.jobs) != 0 {
		t.Fatal("an older run was read")
	}
	f.now = f.now.Add(time.Hour)
	f.run("r-2", "T-2", dispatch.StateReview, time.Minute)
	f.later(time.Hour)
	if len(f.rd.jobs) != 1 || f.rd.jobs[0].ItemID != "R-lessons-T-2" {
		t.Fatalf("jobs = %+v", f.rd.jobs)
	}
}

func TestNeverMoreOpenProposalsThanTheLimit(t *testing.T) {
	f := newFixture(t)
	for i := range MaxOpen - 1 {
		if _, err := retro.FileLessons(f.svc.Retro, fmt.Sprintf("r-%d", i+10), "alpha T-9", []string{"x"}); err != nil {
			t.Fatal(err)
		}
	}
	f.rd.text = withSkill
	f.runs(1)
	f.tick()
	if n, err := f.svc.open(); err != nil || n != MaxOpen {
		t.Fatalf("open %d, %v", n, err)
	}
}
