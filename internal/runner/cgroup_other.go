//go:build !linux

package runner

import "os/exec"

// Prepare is Linux only (cgroup v2); elsewhere runs have no cgroup. The
// runner runs on Linux; other platforms run its tests.
func (rc *RunCgroup) Prepare(*exec.Cmd) {}
