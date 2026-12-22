package runner

import (
	"os/exec"
	"strings"
)

// AgentUser is the user every process of a run runs as (server role:
// baton-agent). The runner runs as another user (baton-runner) that owns
// the delegated cgroup subtree, and starts agents, git and the gate with
// this uid and gid and no supplementary group.
type AgentUser struct {
	Name     string
	UID, GID uint32
}

// runPrep is how every process of a run starts: born in the run's cgroup
// (rc nil = none), as the agent user (s.Agent nil = as the runner, tests and
// other platforms), and cancelling it kills the run's whole cgroup: the
// runner may not signal another user's processes, cgroup.kill needs no such
// permission.
func (s *Server) runPrep(rc *RunCgroup) func(*exec.Cmd) {
	return func(cmd *exec.Cmd) {
		rc.Prepare(cmd)
		s.Agent.apply(cmd)
		if rc == nil || s.Cgroups == nil {
			return
		}
		prev := cmd.Cancel
		cmd.Cancel = func() error {
			if prev != nil {
				_ = prev() // EPERM for another user's process; the cgroup is what counts
			}
			return s.Cgroups.Kill(rc.Dir)
		}
	}
}

// validBranch is git check-ref-format for refs/heads/<branch>, checked in
// Go: the runner starts no git of its own outside a run's cgroup.
func validBranch(b string) bool {
	if b == "" || b == "@" || strings.HasSuffix(b, "/") || strings.HasSuffix(b, ".") ||
		strings.Contains(b, "..") || strings.Contains(b, "//") || strings.Contains(b, "@{") {
		return false
	}
	for _, r := range b {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r) {
			return false
		}
	}
	for _, c := range strings.Split(b, "/") {
		if c == "" || strings.HasPrefix(c, ".") || strings.HasSuffix(c, ".lock") {
			return false
		}
	}
	return true
}
