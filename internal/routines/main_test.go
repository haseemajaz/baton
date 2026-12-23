package routines

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/gitenv/gitenvtest"
	"baton/internal/projects"
	"baton/internal/state"
)

// TestMain isolates HOME (backlog lock files) and git's configuration.
func TestMain(m *testing.M) {
	gitenvtest.DropInjectedConfig()
	home, err := os.MkdirTemp("", "routines-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	gitconfig := filepath.Join(home, "gitconfig")
	if err := os.WriteFile(gitconfig, []byte("[user]\n\tname = Test\n\temail = test@example.invalid\n[maintenance]\n\tauto = false\n[gc]\n\tauto = 0\n"), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for k, v := range map[string]string{"HOME": home, "GIT_CONFIG_GLOBAL": gitconfig, "GIT_CONFIG_NOSYSTEM": "1"} {
		_ = os.Setenv(k, v)
	}
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

// fakeRunner is the dispatcher's RunRoutine: it records the jobs and answers with fn.
type fakeRunner struct {
	mu   sync.Mutex
	jobs []dispatch.RoutineJob
	fn   func(job dispatch.RoutineJob) (dispatch.RoutineResult, error)
	// refuse, when set and non-nil for a job, refuses it before it is admitted (ErrBusy, ErrNotNow).
	refuse func(job dispatch.RoutineJob) error
	// record stores what a finished job cost, as the dispatcher's runs table would.
	record func(job dispatch.RoutineJob, usd float64)
}

func (f *fakeRunner) RunRoutine(_ context.Context, job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
	f.mu.Lock()
	f.jobs = append(f.jobs, job)
	f.mu.Unlock()
	if f.refuse != nil {
		if err := f.refuse(job); err != nil {
			return dispatch.RoutineResult{}, err
		}
	}
	if job.Admitted != nil {
		job.Admitted()
	}
	res := done(job, 0.5, "the report")
	var err error
	if f.fn != nil {
		res, err = f.fn(job)
	}
	if err == nil && f.record != nil && res.Run.USD > 0 {
		f.record(job, res.Run.USD)
	}
	return res, err
}

func (f *fakeRunner) Jobs() []dispatch.RoutineJob {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]dispatch.RoutineJob(nil), f.jobs...)
}

func done(job dispatch.RoutineJob, usd float64, text string) dispatch.RoutineResult {
	return dispatch.RoutineResult{Text: text, Run: dispatch.Run{ID: fmt.Sprintf("r-1-%d", job.RoutineID), ProjectID: job.ProjectID,
		ItemID: "R-1", State: dispatch.StateDone, USD: usd}}
}

// sent collects the messages a Service sends.
type sent struct {
	mu   sync.Mutex
	msgs []string
	err  error
}

func (s *sent) send(title, body string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.msgs = append(s.msgs, title+"\n"+body)
	return nil
}

func (s *sent) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.msgs...)
}

type fixture struct {
	t     *testing.T
	db    *state.DB
	cfg   config.Config
	dir   string
	svc   *Service
	run   *fakeRunner
	sent  *sent
	clock *time.Time
}

// newFixture is a service on a fresh database at 2026-12-21 10:00 Prague, with a fake runner and sender.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Default()
	cfg.WorkProfileName, cfg.RestrictedTerms = "yonder", []string{"yonder"} // the owner's setup
	cfg.Dispatch.TimeZone = "Europe/Prague"
	cfg.DataDir = filepath.Join(dir, "data")
	loc, err := time.LoadLocation("Europe/Prague")
	if err != nil {
		t.Skip("no tzdata")
	}
	f := &fixture{t: t, db: db, cfg: cfg, dir: dir, run: &fakeRunner{}, sent: &sent{}}
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, loc)
	f.clock = &now
	var runN int
	f.run.record = func(job dispatch.RoutineJob, usd float64) {
		runN++
		f.insertRun(fmt.Sprintf("r-fake-%d", runN), job.ProjectID, fmt.Sprintf("%s%d", dispatch.RoutineItemPrefix, job.RoutineID), dispatch.StateDone, *f.clock, usd)
	}
	f.svc = &Service{DB: db, Cfg: cfg, Runner: f.run, Actions: actions.Deps{DB: db}, Send: f.sent.send, Link: "https://baton.example.invalid/routines",
		Now: func() time.Time { return *f.clock }, Every: time.Second}
	return f
}

func (f *fixture) at(h, m int) {
	y, mo, d := f.clock.Date()
	*f.clock = time.Date(y, mo, d, h, m, 0, 0, f.clock.Location())
}

func (f *fixture) advance(d time.Duration) { *f.clock = f.clock.Add(d) }

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func backlogMD(items ...string) string {
	return "# Backlog\n\n## Needs decision\n\n## Ready\n\n" + strings.Join(items, "\n") + "\n\n## In progress\n\n## In review\n\n## Blocked\n\n## Done\n"
}

// repo creates a git repo with a BACKLOG.md and registers it as a tracked project of the profile.
func (f *fixture) repo(name, profile string, items ...string) projects.Project {
	f.t.Helper()
	p := filepath.Join(f.dir, "repos", name)
	if err := os.MkdirAll(p, 0o755); err != nil {
		f.t.Fatal(err)
	}
	git(f.t, p, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(p, "BACKLOG.md"), []byte(backlogMD(items...)), 0o644); err != nil {
		f.t.Fatal(err)
	}
	git(f.t, p, "add", "-A")
	git(f.t, p, "commit", "-q", "-m", "init")
	pr := projects.Project{ID: projects.ID(p), Path: p, Name: name, Profile: profile, Git: true, Track: projects.TrackTracked}
	if _, err := projects.Sync(f.db, []projects.Project{pr}); err != nil {
		f.t.Fatal(err)
	}
	if err := projects.SetTrack(f.db, pr.ID, projects.TrackTracked); err != nil {
		f.t.Fatal(err)
	}
	return pr
}

func (f *fixture) items(p projects.Project) []backlog.Item {
	f.t.Helper()
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		f.t.Fatal(err)
	}
	var out []backlog.Item
	for _, it := range doc.Items() {
		out = append(out, *it)
	}
	return out
}

func (f *fixture) report(p projects.Project) Input {
	return Input{Name: "Weekly research", Kind: KindReport, ProjectID: p.ID, Schedule: Schedule{Kind: Weekly, Weekday: 6, Time: "10:00"},
		Size: "m", Instructions: "Research the market."}
}

func (f *fixture) plan(p projects.Project) Input {
	return Input{Name: "Planner", Kind: KindPlan, ProjectID: p.ID, Schedule: Schedule{Kind: Hourly, Time: "06:15", To: "23:15"},
		Size: "s", ReadyTarget: 3, MaxNew: 2}
}

func (f *fixture) create(in Input) Routine {
	f.t.Helper()
	r, err := f.svc.Create("alex@example.invalid", in)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) runsOf(id int64) []Run {
	f.t.Helper()
	rs, err := Runs(f.db, id, 50)
	if err != nil {
		f.t.Fatal(err)
	}
	return rs
}

// tick runs one scan and waits for the firings it started.
func (f *fixture) tick() {
	f.svc.Tick(context.Background())
	f.svc.Wait()
}

// insertItem adds a raw item line under a section of a project's BACKLOG.md.
func insertItem(t *testing.T, root, section, line string) {
	t.Helper()
	path := filepath.Join(root, "BACKLOG.md")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	heading := "## " + section + "\n"
	s := strings.Replace(string(b), heading, heading+"\n"+line+"\n", 1)
	if s == string(b) {
		t.Fatalf("no section %q", section)
	}
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// backlogClean is a title as the backlog stores it (CleanTitle at the routines' limit).
func backlogClean(s string) string { return backlog.CleanTitle(s, maxTaskTitle) }
