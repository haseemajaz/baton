package runner

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/dispatch"
)

// fakeCgroups is a cgroup v2 subtree on a plain directory: cgroup.procs and
// cgroup.kill are regular files, and every write is recorded.
type fakeCgroups struct {
	t      *testing.T
	root   string
	mu     sync.Mutex
	killed []int
}

func newFakeCgroups(t *testing.T) (*Cgroups, *fakeCgroups) {
	t.Helper()
	f := &fakeCgroups{t: t, root: t.TempDir()}
	c := &Cgroups{Root: f.root, Self: 4242, polls: 1, noJoin: true,
		remove: os.RemoveAll,
		killPID: func(pid int) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.killed = append(f.killed, pid)
			return nil
		}}
	return c, f
}

// procs puts pids into the cgroup at rel ("" = the root), creating it.
func (f *fakeCgroups) procs(rel string, pids ...int) {
	f.t.Helper()
	dir := filepath.Join(f.root, rel)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	var b strings.Builder
	for _, p := range pids {
		b.WriteString(strconv.Itoa(p) + "\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(b.String()), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeCgroups) read(rel string) string {
	b, _ := os.ReadFile(filepath.Join(f.root, rel))
	return strings.TrimSpace(string(b))
}

func (f *fakeCgroups) exists(rel string) bool {
	_, err := os.Stat(filepath.Join(f.root, rel))
	return err == nil
}

func TestOwnCgroup(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"0::/system.slice/baton-runner.service\n", "/sys/fs/cgroup/system.slice/baton-runner.service"},
		{"0::/\n", "/sys/fs/cgroup"}, // cgroup namespace (ProtectControlGroups=private)
		{"12:pids:/x\n0::/a\n", "/sys/fs/cgroup/a"},
	} {
		got, err := ownCgroup([]byte(tc.in), "/sys/fs/cgroup")
		if err != nil || got != tc.want {
			t.Errorf("%q: %q, %v", tc.in, got, err)
		}
	}
	for _, bad := range []string{"", "12:pids:/x\n", "0::relative\n", "0::/../etc\n"} {
		if got, err := ownCgroup([]byte(bad), "/sys/fs/cgroup"); err == nil {
			t.Errorf("%q accepted as %q", bad, got)
		}
	}
}

func TestCgroupsSetupMovesTheRunnerIntoItsLeaf(t *testing.T) {
	c, f := newFakeCgroups(t)
	f.procs("", 4242)
	if err := c.Setup(); err != nil {
		t.Fatal(err)
	}
	if got := f.read("runner/cgroup.procs"); got != "4242" {
		t.Fatalf("runner leaf procs %q", got)
	}
	if err := c.Setup(); err != nil { // a restart finds the leaf
		t.Fatalf("second setup: %v", err)
	}
}

func TestCgroupsRunLifecycle(t *testing.T) {
	c, f := newFakeCgroups(t)
	if err := c.Setup(); err != nil {
		t.Fatal(err)
	}
	rc, err := c.Create("r-1-aaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	if rc.Dir != filepath.Join(f.root, "run-r-1-aaaaaa") || !f.exists("run-r-1-aaaaaa") {
		t.Fatalf("run cgroup %q", rc.Dir)
	}
	// The agent made a sub-cgroup of its own: the kill covers it, the removal too.
	f.procs("run-r-1-aaaaaa/escape", 77)
	if err := c.Kill(rc.Dir); err != nil {
		t.Fatal(err)
	}
	if got := f.read("run-r-1-aaaaaa/cgroup.kill"); got != "1" {
		t.Fatalf("cgroup.kill = %q", got)
	}
	if err := c.Remove(rc.Dir); err != nil {
		t.Fatal(err)
	}
	if f.exists("run-r-1-aaaaaa") {
		t.Fatal("run cgroup left behind")
	}
	// A run id is never reused while its cgroup exists.
	if _, err := c.Create("../runner"); err == nil {
		t.Fatal("a bad run id made a cgroup")
	}
}

func TestCgroupsSweep(t *testing.T) {
	c, f := newFakeCgroups(t)
	if err := c.Setup(); err != nil {
		t.Fatal(err)
	}
	f.procs("runner", 4242, 501)   // an agent process that moved into the runner's leaf
	f.procs("", 502)               // ... into the subtree's root
	f.procs("evil", 503)           // ... into a cgroup it made
	f.procs("run-r-1-aaaaaa", 504) // an active run
	f.procs("run-r-9-ffffff", 505) // a run that is over
	active := map[string]bool{"r-1-aaaaaa": true}

	c.Sweep(active)
	f.mu.Lock()
	killed := slices.Clone(f.killed)
	f.mu.Unlock()
	slices.Sort(killed)
	// During a run too: every process but the runner leaves the runner's
	// leaf (the runner starts every process in a run's cgroup).
	if !slices.Equal(killed, []int{501, 502}) {
		t.Fatalf("killed %v during a run, want every process in the root and the leaf but the runner", killed)
	}
	if f.exists("evil") || f.exists("run-r-9-ffffff") {
		t.Fatal("stray cgroups not killed and removed")
	}
	if !f.exists("run-r-1-aaaaaa") || f.read("run-r-1-aaaaaa/cgroup.kill") != "" {
		t.Fatal("the active run's cgroup was touched")
	}

	// No run active: the inactive run's cgroup goes too.
	f.mu.Lock()
	f.killed = nil
	f.mu.Unlock()
	f.procs("") // the fake does not empty a cgroup when it kills
	f.procs("runner", 4242, 506)
	c.Sweep(nil)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.killed, []int{506}) {
		t.Fatalf("killed %v when idle, want every process but the runner", f.killed)
	}
	if f.exists("run-r-1-aaaaaa") {
		t.Fatal("an inactive run's cgroup survived the idle sweep")
	}
}

// Setup refuses a subtree the runner cannot write (a read-only cgroup mount
// or no Delegate=yes) with a message that says so.
func TestCgroupsSetupRefusesAReadOnlySubtree(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes anywhere")
	}
	c, f := newFakeCgroups(t)
	if err := os.Chmod(f.root, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.root, 0o755) })
	err := c.Setup()
	if err == nil || !strings.Contains(err.Error(), "not writable") || !strings.Contains(err.Error(), "ProtectControlGroups") {
		t.Fatalf("err = %v", err)
	}
}

func TestCgroupsKillWaitsForTheCgroupToEmpty(t *testing.T) {
	c, f := newFakeCgroups(t)
	c.polls, c.pollEvery = 50, 10*time.Millisecond
	f.procs("run-r-1-aaaaaa", 600)
	go func() {
		time.Sleep(50 * time.Millisecond)
		f.procs("run-r-1-aaaaaa") // the kernel emptied it
	}()
	if err := c.Kill(filepath.Join(f.root, "run-r-1-aaaaaa")); err != nil {
		t.Fatal(err)
	}
	if got := f.read("run-r-1-aaaaaa/cgroup.procs"); got != "" {
		t.Fatalf("Kill returned before the cgroup emptied: %q", got)
	}
}

func TestCgroupsRunLimits(t *testing.T) {
	c, f := newFakeCgroups(t)
	c.MemoryMax, c.PidsMax = 3<<30, 2048
	if err := os.WriteFile(filepath.Join(f.root, "cgroup.controllers"), []byte("cpu io memory pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := c.Setup(); err != nil {
		t.Fatal(err)
	}
	if got := f.read("cgroup.subtree_control"); !strings.Contains(got, "+pids") {
		t.Fatalf("subtree_control %q: controllers not enabled", got)
	}
	rc, err := c.Create("r-1-aaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	for file, want := range map[string]string{
		"memory.max": "3221225472", "memory.oom.group": "1", "memory.swap.max": "0", "pids.max": "2048",
	} {
		if got := f.read("run-r-1-aaaaaa/" + file); got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
	// The kernel counts OOM kills in memory.events.
	if n := rc.OOMKills(); n != 0 {
		t.Fatalf("oom kills %d before any", n)
	}
	if err := os.WriteFile(filepath.Join(rc.Dir, "memory.events"), []byte("low 0\nhigh 0\nmax 7\noom 2\noom_kill 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if n := rc.OOMKills(); n != 3 {
		t.Fatalf("oom kills %d, want 3", n)
	}
}

func TestCgroupsNoLimitsTouchNoController(t *testing.T) {
	c, f := newFakeCgroups(t)
	if err := c.Setup(); err != nil {
		t.Fatal(err)
	}
	if f.exists("cgroup.subtree_control") {
		t.Fatal("subtree_control written without limits")
	}
	rc, err := c.Create("r-2-bbbbbb")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	if f.exists("run-r-2-bbbbbb/memory.max") || f.exists("run-r-2-bbbbbb/pids.max") {
		t.Fatal("limit files written with no limit set")
	}
}

func TestCgroupsRefuseMissingController(t *testing.T) {
	c, f := newFakeCgroups(t)
	c.MemoryMax = 1 << 30
	if err := os.WriteFile(filepath.Join(f.root, "cgroup.controllers"), []byte("cpu io\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := c.Setup()
	if err == nil || !strings.Contains(err.Error(), "memory") || !strings.Contains(err.Error(), "run_memory_mb") {
		t.Fatalf("a subtree without the memory controller was accepted: %v", err)
	}
}

// A panic inside a run must still end the run's cgroup and unregister the run: a leaked
// registration would refuse the same id for ever and a leaked cgroup would keep its
// processes. The panic itself goes on to the connection's safego.Do.
func TestExecuteRunCleansUpWhenExecutePanics(t *testing.T) {
	cg, f := newFakeCgroups(t)
	s := &Server{Cgroups: cg, runs: map[string]context.CancelFunc{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	s.execHook = func(context.Context, dispatch.RemoteRequest, *RunCgroup) dispatch.RemoteResult {
		panic("nil map in a helper")
	}
	rc, err := s.register("r-1-aaaaaa", func() {})
	if err != nil {
		t.Fatal(err)
	}
	if !f.exists("run-r-1-aaaaaa") {
		t.Fatal("the run's cgroup was not made")
	}
	var got any
	func() {
		defer func() { got = recover() }()
		s.executeRun(context.Background(), dispatch.RemoteRequest{RunID: "r-1-aaaaaa"}, rc)
	}()
	if got == nil {
		t.Fatal("the panic was swallowed: the connection's safego.Do must see it")
	}
	if f.exists("run-r-1-aaaaaa") {
		t.Error("the run's cgroup is still there after the panic")
	}
	s.mu.Lock()
	_, left := s.runs["r-1-aaaaaa"]
	s.mu.Unlock()
	if left {
		t.Error("the run is still registered after the panic")
	}
	// The same id can run again.
	if _, err := s.register("r-1-aaaaaa", func() {}); err != nil {
		t.Errorf("register again: %v", err)
	}
}

// A panic in a clean-up sweep must not leave "sweeping" set, which would stop all later sweeps.
func TestSweepPanicDoesNotStopLaterSweeps(t *testing.T) {
	s := &Server{Home: t.TempDir(), runs: map[string]context.CancelFunc{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	calls := 0
	s.sweepHook = func() {
		calls++
		panic("sweep bug")
	}
	s.cleanRunDirsAsync(context.Background())
	s.wg.Wait()
	s.mu.Lock()
	sweeping := s.sweeping
	s.mu.Unlock()
	if sweeping || calls != 1 {
		t.Fatalf("sweeping %v after %d sweeps", sweeping, calls)
	}
	s.cleanRunDirsAsync(context.Background()) // a later one still runs
	s.wg.Wait()
	if calls != 2 {
		t.Fatalf("the second sweep did not run (%d)", calls)
	}
}
