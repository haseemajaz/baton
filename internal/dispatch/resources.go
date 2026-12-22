package dispatch

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"baton/internal/config"
	"baton/internal/state"
)

// ReasonResources prefixes why the host is too full to start a run.
const ReasonResources = "host short of resources"

// HostProbe reads what the resource check needs; tests replace it.
type HostProbe struct {
	// FreeDiskPercent is the free share (0-100) of the filesystem of path.
	FreeDiskPercent func(path string) (float64, error)
	// MemAvailableMB is the memory a new run could use, in MB. An error wrapping
	// errors.ErrUnsupported means this host has no such number (not Linux) and is
	// silent; any other error is reported as "memory check unavailable".
	MemAvailableMB func() (int64, error)
}

// SystemProbe reads the real machine.
func SystemProbe() HostProbe {
	return HostProbe{FreeDiskPercent: freeDiskPercent, MemAvailableMB: memAvailableMB}
}

// Resources is the dispatcher's host check: Check returns why no run should be
// started now and which checks could not be done. Paths are the directories runs
// write to (worktrees, the agent home); the fullest one decides. A probe that fails
// never blocks dispatch (a broken probe must not stop all work), but it is said in the
// status and the log: a gate that silently does nothing is worse than none.
type Resources struct {
	Paths              []string
	MinFreeDiskPercent int
	MinMemAvailableMB  int
	Probe              HostProbe
}

// Low reports the reason, "" when the host has room.
func (r Resources) Low() string {
	low, _ := r.Check()
	return low
}

// Check returns the reason a run should not start ("" = room) and notes for the checks
// that could not be done ("memory check unavailable (...)", "disk check unavailable (...)").
func (r Resources) Check() (low string, unavailable []string) {
	var why []string
	if r.MinFreeDiskPercent > 0 && r.Probe.FreeDiskPercent != nil {
		for _, p := range r.Paths {
			if p == "" {
				continue
			}
			free, err := r.Probe.FreeDiskPercent(p)
			if err != nil {
				unavailable = append(unavailable, fmt.Sprintf("disk check unavailable for %s (%v)", p, err))
				continue
			}
			if free < float64(r.MinFreeDiskPercent) {
				why = append(why, fmt.Sprintf("disk of %s %.0f%% free (< %d%%)", p, free, r.MinFreeDiskPercent))
				break
			}
		}
	}
	if r.MinMemAvailableMB > 0 && r.Probe.MemAvailableMB != nil {
		mb, err := r.Probe.MemAvailableMB()
		switch {
		case errors.Is(err, errors.ErrUnsupported):
		case err != nil:
			unavailable = append(unavailable, fmt.Sprintf("memory check unavailable (%v)", err))
		case mb < int64(r.MinMemAvailableMB):
			note := ""
			if memApproximate.Load() {
				note = "; approximate: estimated from /sys because /proc/meminfo is hidden, a little high"
			}
			why = append(why, fmt.Sprintf("%d MB memory available (< %d MB%s)", mb, r.MinMemAvailableMB, note))
		}
	}
	if len(why) > 0 {
		low = ReasonResources + ": " + strings.Join(why, "; ")
	}
	return low, unavailable
}

func freeDiskPercent(path string) (float64, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return 0, err
	}
	if fs.Blocks == 0 {
		return 100, nil
	}
	return float64(fs.Bavail) / float64(fs.Blocks) * 100, nil
}

// Where the memory numbers come from. The server unit (baton.service) has ProcSubset=pid,
// which hides /proc/meminfo, so /proc is only the first choice; the per-node meminfo in /sys
// (readable under ProtectKernelTunables, which makes /sys read-only, not hidden) is the second.
// The cgroup files are no help: the root cgroup has no memory.current, and baton.service's own
// cgroup only knows Baton. The runner has the same ProcSubset and could not read more.
var (
	procMeminfo = "/proc/meminfo"
	sysNodesDir = "/sys/devices/system/node"
)

func memAvailableMB() (int64, error) {
	if runtime.GOOS != "linux" {
		return 0, fmt.Errorf("memory: %w", errors.ErrUnsupported)
	}
	return readMemAvailable(procMeminfo, sysNodesDir)
}

// readMemAvailable tries /proc/meminfo's MemAvailable, then the sum over the NUMA nodes' meminfo
// of MemFree + Active(file) + Inactive(file) + SReclaimable (the kernel's own estimate, without
// its watermark correction: a little optimistic, good enough for a 1.5 GB gate).
// memApproximate is true while the memory number comes from the /sys estimate, so the status
// text says it is approximate.
var memApproximate atomic.Bool

func readMemAvailable(proc, nodes string) (int64, error) {
	if f, err := os.Open(proc); err == nil {
		mb, ok := parseMemAvailable(f)
		_ = f.Close()
		if ok {
			memApproximate.Store(false)
			return mb, nil
		}
	}
	memApproximate.Store(true) // the /sys estimate below, when it works, is not the kernel's MemAvailable
	dirs, _ := filepath.Glob(filepath.Join(nodes, "node[0-9]*"))
	var kb int64
	found := 0
	for _, d := range dirs {
		f, err := os.Open(filepath.Join(d, "meminfo"))
		if err != nil {
			continue
		}
		n, ok := parseNodeAvailable(f)
		_ = f.Close()
		if ok {
			kb += n
			found++
		}
	}
	if found == 0 {
		return 0, errors.New("neither /proc/meminfo nor /sys/devices/system/node/*/meminfo can be read")
	}
	return kb / 1024, nil
}

// parseNodeAvailable reads one node's meminfo ("Node 0 MemFree:   123 kB") and returns the
// estimate in kB; ok is false when a needed line is missing.
func parseNodeAvailable(r io.Reader) (int64, bool) {
	want := map[string]int64{"MemFree": -1, "Active(file)": -1, "Inactive(file)": -1, "SReclaimable": -1}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 4 || f[0] != "Node" {
			continue
		}
		key := strings.TrimSuffix(f[2], ":")
		if _, ok := want[key]; !ok {
			continue
		}
		kb, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil {
			return 0, false
		}
		want[key] = kb
	}
	var sum int64
	for _, v := range want {
		if v < 0 {
			return 0, false
		}
		sum += v
	}
	return sum, true
}

// parseMemAvailable reads the MemAvailable line (kB) of /proc/meminfo.
func parseMemAvailable(r io.Reader) (int64, bool) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), "MemAvailable:")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 1 {
			return 0, false
		}
		kb, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			return 0, false
		}
		return kb / 1024, true
	}
	return 0, false
}

// ResourcesFor is the host check of cfg: the disks runs write to (worktrees,
// the data dir and the agent home) and the configured minimums. It is for the
// server role only, the shared VM that agents run on unattended: a Mac's disk
// (APFS shares one container with everything else) and memory (macOS caches
// what it can) say little about whether a run fits. nil when off.
func ResourcesFor(cfg config.Config) *Resources {
	if cfg.Role != config.RoleServer || (cfg.Dispatch.MinFreeDiskPercent == 0 && cfg.Dispatch.MinMemAvailableMB == 0) {
		return nil
	}
	paths := []string{worktreesDir(cfg), cfg.DataDir, cfg.Server.AgentHome}
	return &Resources{Paths: paths, MinFreeDiskPercent: cfg.Dispatch.MinFreeDiskPercent,
		MinMemAvailableMB: cfg.Dispatch.MinMemAvailableMB, Probe: SystemProbe()}
}

// OverdueRuns lists the ids of runs still "running" more than grace past their
// deadline: the size's timeout plus the gate's (CheckTimeout). Such a run is
// stuck (a hung runner call, a lost process); health reports it. Runs of unknown
// size use the m timeout.
func OverdueRuns(db *state.DB, cfg config.Config, now time.Time, grace time.Duration) ([]string, error) {
	runs, err := listRuns(db, `WHERE state = ?`, StateRunning)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, r := range runs {
		min := cfg.Dispatch.TimeoutMin[r.Size]
		if min <= 0 {
			min = cfg.Dispatch.TimeoutMin["m"]
		}
		if deadline := r.Started.Add(time.Duration(min)*time.Minute + CheckTimeout + grace); !r.Started.IsZero() && now.After(deadline) {
			ids = append(ids, r.ID)
		}
	}
	return ids, nil
}
