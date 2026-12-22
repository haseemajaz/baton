package dispatch

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/safego"
	"baton/internal/settings"
)

func probe(free float64, freeErr error, mem int64, memOK bool) HostProbe {
	return HostProbe{
		FreeDiskPercent: func(string) (float64, error) { return free, freeErr },
		MemAvailableMB: func() (int64, error) {
			if !memOK {
				return 0, errors.ErrUnsupported
			}
			return mem, nil
		},
	}
}

func TestResourcesLow(t *testing.T) {
	for _, tc := range []struct {
		name string
		r    Resources
		want string // substring of the reason, "" = none
	}{
		{"enough", Resources{Paths: []string{"/w"}, MinFreeDiskPercent: 10, MinMemAvailableMB: 1536, Probe: probe(40, nil, 4000, true)}, ""},
		{"disk full", Resources{Paths: []string{"/w"}, MinFreeDiskPercent: 10, Probe: probe(6, nil, 4000, true)}, "6% free"},
		{"memory low", Resources{Paths: []string{"/w"}, MinMemAvailableMB: 1536, Probe: probe(50, nil, 900, true)}, "900 MB memory available"},
		{"both", Resources{Paths: []string{"/w"}, MinFreeDiskPercent: 10, MinMemAvailableMB: 1536, Probe: probe(5, nil, 100, true)}, "; "},
		{"checks off", Resources{Paths: []string{"/w"}, Probe: probe(1, nil, 1, true)}, ""},
		{"unreadable disk does not block", Resources{Paths: []string{"/w"}, MinFreeDiskPercent: 10, Probe: probe(0, errors.New("x"), 0, false)}, ""},
		{"memory of a host without the number does not block", Resources{Paths: []string{"/w"}, MinMemAvailableMB: 1536, Probe: probe(50, nil, 0, false)}, ""},
		{"empty path skipped", Resources{Paths: []string{""}, MinFreeDiskPercent: 10, Probe: probe(1, nil, 0, false)}, ""},
	} {
		got := tc.r.Low()
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want substring %q", tc.name, got, tc.want)
		}
		if got != "" && !strings.HasPrefix(got, ReasonResources) {
			t.Errorf("%s: reason %q lacks the prefix", tc.name, got)
		}
	}
}

func TestParseMemAvailable(t *testing.T) {
	mb, ok := parseMemAvailable(strings.NewReader("MemTotal:       11534336 kB\nMemFree:  1000 kB\nMemAvailable:    2097152 kB\n"))
	if !ok || mb != 2048 {
		t.Fatalf("%d %v", mb, ok)
	}
	for _, bad := range []string{"", "MemTotal: 1 kB\n", "MemAvailable:\n", "MemAvailable: x kB\n"} {
		if _, ok := parseMemAvailable(strings.NewReader(bad)); ok {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestResourcesFor(t *testing.T) {
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.Server.AgentHome = "/srv/agent"
	r := ResourcesFor(cfg)
	if r == nil || r.MinFreeDiskPercent != 10 || r.MinMemAvailableMB != 1536 || len(r.Paths) != 3 || r.Paths[2] != "/srv/agent" {
		t.Fatalf("%+v", r)
	}
	cfg.Dispatch.MinFreeDiskPercent, cfg.Dispatch.MinMemAvailableMB = 0, 0
	if ResourcesFor(cfg) != nil {
		t.Fatal("checks off still make a check")
	}
	cfg = config.Default() // local role (a Mac): no host check
	if ResourcesFor(cfg) != nil {
		t.Fatal("the local role got a host check")
	}
}

func TestTickStartsNothingOnAFullHost(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Job @agent"))
	d := f.dispatcher(commitRunner(t), true)
	d.Resources = &Resources{Paths: []string{f.dir}, MinFreeDiskPercent: 10, Probe: probe(3, nil, 0, false)}
	started, err := d.Tick(context.Background())
	d.Wait()
	if err != nil || len(started) != 0 {
		t.Fatalf("a full disk still started %d runs (%v)", len(started), err)
	}
	if f.item(p, "T-1").Status != backlog.Ready {
		t.Fatal("the item left Ready")
	}
	st, err := d.Status(day)
	if err != nil || !strings.Contains(st.Reason, "3% free") {
		t.Fatalf("status reason %q (%v) does not say why", st.Reason, err)
	}
	// Room again: the next tick starts it.
	d.Resources.Probe = probe(50, nil, 0, false)
	started, err = d.Tick(context.Background())
	d.Wait()
	if err != nil || len(started) != 1 {
		t.Fatalf("after recovery: %d started (%v)", len(started), err)
	}
}

// A panic in the agent's goroutine must not take the process down or leave the run
// "running": the run fails, its item is Blocked with the panic reason, and Wait returns.
func TestPanicInARunFailsTheRun(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Job @agent"))
	var reported atomic.Int32
	safego.SetReporter(func(safego.Report) { reported.Add(1) })
	t.Cleanup(func() { safego.SetReporter(nil) })
	boom := &fakeRunner{fn: func(context.Context, RunSpec) RunResult { panic("nil map in the engine adapter") }}
	d := f.dispatcher(boom, true)
	started, err := d.Tick(context.Background())
	d.Wait() // returns: the goroutine's deferred Done ran
	if err != nil || len(started) != 1 {
		t.Fatalf("%d started (%v)", len(started), err)
	}
	runs, err := ListRuns(f.db, StateRunning)
	if err != nil || len(runs) != 0 {
		t.Fatalf("a run is still running after the panic: %v %v", runs, err)
	}
	run, err := GetRun(f.db, p.ID, "T-1")
	if err != nil || run.State != StateFailed || run.Reason != ReasonPanic {
		t.Fatalf("run %+v (%v)", run, err)
	}
	if it := f.item(p, "T-1"); it.Status != backlog.Blocked {
		t.Fatalf("item is %v, want Blocked", it.Status)
	}
	if reported.Load() != 1 {
		t.Fatalf("panic reported %d times", reported.Load())
	}
	if _, ok := d.active.Load(started[0].ID); ok {
		t.Fatal("the run is still owned by the dispatcher")
	}
}

func TestOverdueRuns(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Job @agent"))
	// Size m: 45 min agent + 30 min gate + 30 min grace = 105 min.
	f.insertRun("r-old", p.ID, "T-1", "claude", "running", day.Add(-2*time.Hour), 0, 0)
	f.insertRun("r-new", p.ID, "T-2", "claude", "running", day.Add(-time.Hour), 0, 0)
	f.insertRun("r-done", p.ID, "T-3", "claude", "review", day.Add(-10*time.Hour), 0, 0)
	ids, err := OverdueRuns(f.db, f.cfg, day, 30*time.Minute)
	if err != nil || len(ids) != 1 || ids[0] != "r-old" {
		t.Fatalf("overdue %v (%v), want only r-old", ids, err)
	}
	if ids, _ := OverdueRuns(f.db, f.cfg, day, 4*time.Hour); len(ids) != 0 {
		t.Fatalf("with 4 h grace: %v", ids)
	}
}

func TestBeatRecordsTheTick(t *testing.T) {
	f := newFixture(t)
	d := f.dispatcher(commitRunner(t), true)
	d.Beat()
	if got := settings.Get(f.db, settings.KeyDispatchTick, ""); got != strconv.FormatInt(day.Unix(), 10) {
		t.Fatalf("beat = %q", got)
	}
}

// An unreadable probe never blocks, but it is said: the status shows "memory check unavailable"
// and "disk check unavailable", and the log says it once, not on every tick.
func TestUnavailableProbesAreReported(t *testing.T) {
	r := Resources{Paths: []string{"/w"}, MinFreeDiskPercent: 10, MinMemAvailableMB: 1536, Probe: HostProbe{
		FreeDiskPercent: func(string) (float64, error) { return 0, errors.New("statfs: permission denied") },
		MemAvailableMB:  func() (int64, error) { return 0, errors.New("meminfo unreadable") },
	}}
	low, un := r.Check()
	if low != "" || len(un) != 2 || !strings.Contains(un[0], "disk check unavailable for /w") || !strings.Contains(un[1], "memory check unavailable (meminfo unreadable)") {
		t.Fatalf("low %q unavailable %q", low, un)
	}
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Job @agent"))
	d := f.dispatcher(commitRunner(t), true)
	d.Resources = &r
	st, err := d.Status(day)
	if err != nil || !strings.Contains(st.Reason, "memory check unavailable") || !strings.Contains(st.Reason, "disk check unavailable") {
		t.Fatalf("status reason %q (%v)", st.Reason, err)
	}
	var logged strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	for range 3 {
		if _, err := d.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		d.Wait()
	}
	if n := strings.Count(logged.String(), "a host check cannot run"); n != 1 {
		t.Errorf("logged %d times, want once:\n%s", n, logged.String())
	}
	// It does not block: the item starts.
	if f.item(p, "T-1").Status == backlog.Ready {
		t.Error("an unreadable probe blocked the run")
	}
}

func TestParseNodeAvailableAndFallback(t *testing.T) {
	node := "Node 0 MemTotal:       11534336 kB\nNode 0 MemFree:         1000000 kB\nNode 0 Active(file):     500000 kB\nNode 0 Inactive(file):   700000 kB\nNode 0 SReclaimable:     200000 kB\n"
	if kb, ok := parseNodeAvailable(strings.NewReader(node)); !ok || kb != 2400000 {
		t.Fatalf("%d %v", kb, ok)
	}
	if _, ok := parseNodeAvailable(strings.NewReader("Node 0 MemFree: 1 kB\n")); ok {
		t.Error("a node without the file lines parsed")
	}
	dir := t.TempDir()
	// ProcSubset=pid: /proc/meminfo is not there; the nodes are.
	for _, n := range []string{"node0", "node1"} {
		if err := os.MkdirAll(filepath.Join(dir, n), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, n, "meminfo"), []byte(node), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mb, err := readMemAvailable(filepath.Join(dir, "no-such-meminfo"), dir)
	if err != nil || mb != 2*2400000/1024 {
		t.Fatalf("fallback: %d %v", mb, err)
	}
	// The status text says the number is an estimate.
	low := (&Resources{MinMemAvailableMB: 1 << 20, Probe: HostProbe{MemAvailableMB: func() (int64, error) { return 100, nil }}}).Low()
	if !strings.Contains(low, "approximate") {
		t.Errorf("reason %q does not say the /sys number is approximate", low)
	}
	// /proc/meminfo wins when it is readable.
	proc := filepath.Join(dir, "meminfo")
	if err := os.WriteFile(proc, []byte("MemAvailable: 2097152 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if mb, err := readMemAvailable(proc, dir); err != nil || mb != 2048 {
		t.Fatalf("proc: %d %v", mb, err)
	}
	if low := (&Resources{MinMemAvailableMB: 1 << 20, Probe: HostProbe{MemAvailableMB: func() (int64, error) { return 100, nil }}}).Low(); strings.Contains(low, "approximate") {
		t.Errorf("reason %q calls the /proc number approximate", low)
	}
	if _, err := readMemAvailable(filepath.Join(dir, "x"), filepath.Join(dir, "none")); err == nil {
		t.Error("no source must be an error, not 0 MB")
	}
}

// A panic while RunRoutine holds the dispatcher's start lock must release it: with the lock
// leaked, every later start (Tick, Run now, routines) would block for ever.
func TestRunRoutinePanicReleasesTheStartLock(t *testing.T) {
	d := &Dispatcher{} // no DB: startRoutine dereferences it and panics
	func() {
		defer func() {
			if recover() == nil {
				t.Error("expected the panic to reach the caller")
			}
		}()
		_, _ = d.RunRoutine(context.Background(), RoutineJob{ProjectID: "p"})
	}()
	if !d.mu.TryLock() {
		t.Fatal("the dispatcher's start lock is still held after the panic")
	}
	d.mu.Unlock()
}
