package runner

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Cgroups is the runner's delegated cgroup v2 subtree (baton-runner.service,
// Delegate=yes). The runner lives in the leaf "runner"; every run gets its
// own child "run-<id>" that all of the run's processes are born into
// (clone3 CLONE_INTO_CGROUP), so setsid, a changed environment or another
// working directory cannot hide one: cgroup.kill ends the whole run. The
// subtree and every cgroup the runner makes belong to the runner's user
// (baton-runner) with the kernel's default modes, so agents (baton-agent)
// cannot freeze, kill or migrate anything in it, nor make cgroups of their
// own. Sweep still kills whatever is not where it belongs.
type Cgroups struct {
	// Root is the service's cgroup directory.
	Root string
	// MemoryMax (bytes) and PidsMax are written to every run's cgroup
	// (memory.max, pids.max); 0 = no limit of that kind. A run that exceeds
	// its memory is OOM-killed as a whole (memory.oom.group), not the host.
	MemoryMax int64
	PidsMax   int
	// Self is the runner's pid.
	Self int

	// remove removes one cgroup directory (rmdir on cgroupfs).
	remove func(string) error
	// killPID kills one process.
	killPID func(pid int) error
	// Kill waits up to polls*pollEvery for a killed cgroup to empty.
	polls     int
	pollEvery time.Duration
	// noJoin is set by tests whose Root is no cgroupfs: no process can start inside it.
	noJoin bool
}

const (
	runnerLeaf = "runner"
	runPrefix  = "run-"
	cgroupMnt  = "/sys/fs/cgroup"
)

// SystemCgroups is the cgroup subtree this process runs in (Linux, cgroup
// v2). With ProtectControlGroups=private the unit runs in its own cgroup
// namespace and its subtree is the mount's root.
func SystemCgroups() (*Cgroups, error) {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return nil, fmt.Errorf("runner: cgroup: %w", err)
	}
	root, err := ownCgroup(b, cgroupMnt)
	if err != nil {
		return nil, err
	}
	return &Cgroups{Root: root, Self: os.Getpid(), remove: os.Remove,
		killPID: func(pid int) error { return syscall.Kill(pid, syscall.SIGKILL) }, polls: 100, pollEvery: 20 * time.Millisecond}, nil
}

// ownCgroup reads the cgroup v2 path ("0::<path>") from /proc/self/cgroup.
func ownCgroup(procSelfCgroup []byte, mount string) (string, error) {
	for _, line := range strings.Split(string(procSelfCgroup), "\n") {
		p, ok := strings.CutPrefix(line, "0::")
		if !ok {
			continue
		}
		if !strings.HasPrefix(p, "/") || filepath.Clean(p) != p || slices.Contains(strings.Split(p, "/"), "..") {
			return "", fmt.Errorf("runner: odd cgroup path %q", p)
		}
		return filepath.Join(mount, p), nil
	}
	return "", errors.New("runner: no cgroup v2 path in /proc/self/cgroup (cgroup v2 and Delegate=yes are required)")
}

// Setup checks that the delegated subtree is writable and moves the runner
// into its leaf: a cgroup with children holds no processes of its own.
func (c *Cgroups) Setup() error {
	if err := writable(c.Root); err != nil {
		return fmt.Errorf("runner: the delegated cgroup %s is not writable by this user (%w): baton-runner.service needs "+
			"Delegate=yes and a writable cgroup mount (ProtectControlGroups=private); see deploy/README.md, Agent isolation", c.Root, err)
	}
	leaf := filepath.Join(c.Root, runnerLeaf)
	if err := os.Mkdir(leaf, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("runner: cgroup %s: %w (is Delegate=yes set?)", leaf, err)
	}
	if err := writeCg(filepath.Join(leaf, "cgroup.procs"), strconv.Itoa(c.Self)); err != nil {
		return fmt.Errorf("runner: move into %s: %w", leaf, err)
	}
	// The root holds no process now, so its children may get controllers.
	return c.enableControllers()
}

// enableControllers turns memory and pids on for the runs' cgroups (the
// limits need them in the root's cgroup.subtree_control; Delegate=yes lets
// the runner write it). Without limits nothing is touched. A subtree that
// cannot offer a controller it must limit is an error: the runner refuses
// to start instead of running agents without the limit the operator set.
func (c *Cgroups) enableControllers() error {
	var want []string
	if c.MemoryMax > 0 {
		want = append(want, "memory")
	}
	if c.PidsMax > 0 {
		want = append(want, "pids")
	}
	if len(want) == 0 {
		return nil
	}
	if b, err := os.ReadFile(filepath.Join(c.Root, "cgroup.controllers")); err == nil {
		have := strings.Fields(string(b))
		for _, w := range want {
			if !slices.Contains(have, w) {
				return fmt.Errorf("runner: the cgroup %s offers no %q controller (have %v): baton-runner.service needs Delegate=yes and a kernel with cgroup v2 %s; "+
					"or set server.run_memory_mb / run_pids_max to 0 in /etc/baton-runner/config.toml (no per-run limit)", c.Root, w, have, w)
			}
		}
	}
	var on []string
	if b, err := os.ReadFile(filepath.Join(c.Root, "cgroup.subtree_control")); err == nil {
		on = strings.Fields(string(b))
	}
	for _, w := range want {
		if slices.Contains(on, w) {
			continue
		}
		if err := writeCg(filepath.Join(c.Root, "cgroup.subtree_control"), "+"+w); err != nil {
			return fmt.Errorf("runner: enable the %s controller in %s: %w (Delegate=yes?)", w, c.Root, err)
		}
	}
	return nil
}

// limit writes the run limits into a fresh cgroup. Memory is a hard limit
// of the whole run, page cache included (the kernel reclaims cache first);
// memory.oom.group makes an OOM kill take the run's processes together so
// no half-dead test process tree is left behind.
func (c *Cgroups) limit(dir string) error {
	if c.MemoryMax > 0 {
		if err := writeCg(filepath.Join(dir, "memory.max"), strconv.FormatInt(c.MemoryMax, 10)); err != nil {
			return fmt.Errorf("runner: memory.max of %s: %w", dir, err)
		}
		_ = writeCg(filepath.Join(dir, "memory.oom.group"), "1") // kernel 4.19+; the limit holds without it
		_ = writeCg(filepath.Join(dir, "memory.swap.max"), "0")  // no swap: swapping is only a slow way to exceed the limit
	}
	if c.PidsMax > 0 {
		if err := writeCg(filepath.Join(dir, "pids.max"), strconv.Itoa(c.PidsMax)); err != nil {
			return fmt.Errorf("runner: pids.max of %s: %w", dir, err)
		}
	}
	return nil
}

// OOMKills is the number of times the kernel's OOM killer ended a process of
// the run (memory.events oom_kill), 0 when unknown.
func (rc *RunCgroup) OOMKills() int {
	if rc == nil {
		return 0
	}
	b, err := os.ReadFile(filepath.Join(rc.Dir, "memory.events"))
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "oom_kill "); ok {
			n, _ := strconv.Atoi(strings.TrimSpace(v))
			return n
		}
	}
	return 0
}

// RunCgroup is one run's cgroup; the open directory is what new processes
// are placed into.
type RunCgroup struct {
	Dir string
	f   *os.File
}

// Close releases the directory handle.
func (rc *RunCgroup) Close() error {
	if rc == nil || rc.f == nil {
		return nil
	}
	return rc.f.Close()
}

// Create makes the cgroup of run id (a stale one of the same id is killed
// and removed first).
func (c *Cgroups) Create(id string) (*RunCgroup, error) {
	if !validRunID(id) {
		return nil, fmt.Errorf("runner: bad run id %q", id)
	}
	dir := filepath.Join(c.Root, runPrefix+id)
	if _, err := os.Lstat(dir); err == nil {
		_ = c.Kill(dir)
		if err := c.Remove(dir); err != nil {
			return nil, err
		}
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, fmt.Errorf("runner: cgroup: %w", err)
	}
	if err := c.limit(dir); err != nil {
		_ = c.Remove(dir)
		return nil, err
	}
	if c.noJoin {
		return &RunCgroup{Dir: dir}, nil
	}
	f, err := os.Open(dir)
	if err != nil {
		_ = c.Remove(dir)
		return nil, fmt.Errorf("runner: cgroup: %w", err)
	}
	return &RunCgroup{Dir: dir, f: f}, nil
}

// Kill kills every process in dir and below (cgroup.kill, or one by one on
// a kernel without it) and waits a little for the cgroup to empty. The
// wait is best effort: a cgroup still busy makes Remove fail, and the next
// Sweep tries again.
func (c *Cgroups) Kill(dir string) error {
	if err := writeCg(filepath.Join(dir, "cgroup.kill"), "1"); err != nil {
		pids := procsBelow(dir)
		var errs []error
		for _, pid := range pids {
			if kerr := c.killPID(pid); kerr != nil && !errors.Is(kerr, syscall.ESRCH) {
				errs = append(errs, kerr)
			}
		}
		if len(errs) > 0 {
			return fmt.Errorf("runner: kill cgroup %s: %w", dir, errors.Join(append(errs, err)...))
		}
	}
	for range c.polls {
		if empty(dir) {
			break
		}
		time.Sleep(c.pollEvery)
	}
	return nil
}

// Remove removes dir and the cgroups an agent made below it, deepest first.
func (c *Cgroups) Remove(dir string) error {
	var dirs []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	slices.Reverse(dirs)
	var errs []error
	for _, d := range dirs {
		if err := c.remove(d); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("runner: remove cgroup %s: %w", dir, errors.Join(errs...))
	}
	return nil
}

// Sweep kills what does not belong where it is: every process in the
// subtree's root, every process in the runner's leaf but the runner (every
// process the runner starts is born in a run's cgroup, so nothing else
// belongs there, during a run or not), and every cgroup that is neither
// the runner's leaf nor an active run's (killed with cgroup.kill and
// removed). A process of another user that kill(2) may not signal is still
// ended by cgroup.kill of its cgroup.
func (c *Cgroups) Sweep(active map[string]bool) {
	for _, pid := range procs(c.Root) {
		_ = c.killPID(pid)
	}
	for _, pid := range procsBelow(filepath.Join(c.Root, runnerLeaf)) {
		if pid != c.Self {
			_ = c.killPID(pid)
		}
	}
	ents, err := os.ReadDir(c.Root)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.IsDir() || e.Name() == runnerLeaf {
			continue
		}
		if id, ok := strings.CutPrefix(e.Name(), runPrefix); ok && active[id] {
			continue
		}
		dir := filepath.Join(c.Root, e.Name())
		_ = c.Kill(dir)
		_ = c.Remove(dir)
	}
}

// writable reports whether this user may create cgroups in dir (W_OK on
// the directory; a read-only mount fails with EROFS).
func writable(dir string) error {
	return syscall.Access(dir, 0o2)
}

func writeCg(path, v string) error { return os.WriteFile(path, []byte(v), 0o644) }

// procs lists the pids in one cgroup.
func procs(dir string) []int {
	b, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return nil
	}
	var out []int
	for _, f := range strings.Fields(string(b)) {
		if pid, err := strconv.Atoi(f); err == nil && pid > 0 {
			out = append(out, pid)
		}
	}
	return out
}

// procsBelow lists the pids in dir and every cgroup below it.
func procsBelow(dir string) []int {
	var out []int
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			out = append(out, procs(p)...)
		}
		return nil
	})
	return out
}

// empty reports whether no process is left in dir or below (cgroup.events
// "populated 0"; without that file, every cgroup.procs is empty).
func empty(dir string) bool {
	if b, err := os.ReadFile(filepath.Join(dir, "cgroup.events")); err == nil {
		return bytes.Contains(b, []byte("populated 0"))
	}
	return len(procsBelow(dir)) == 0
}
