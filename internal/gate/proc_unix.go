//go:build unix

package gate

import (
	"os/exec"
	"syscall"
)

// setProcGroup runs the check in its own process group so a timeout kills
// child processes too (go test, npx, pwsh).
func setProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
