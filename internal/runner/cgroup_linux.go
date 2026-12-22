//go:build linux

package runner

import (
	"os/exec"
	"syscall"
)

// Prepare makes cmd start inside the run's cgroup (clone3 with
// CLONE_INTO_CGROUP): the process is never anywhere else, not even briefly.
func (rc *RunCgroup) Prepare(cmd *exec.Cmd) {
	if rc == nil || rc.f == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.UseCgroupFD = true
	cmd.SysProcAttr.CgroupFD = int(rc.f.Fd())
}
