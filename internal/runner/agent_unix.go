//go:build unix

package runner

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// apply makes cmd run as the agent user: its uid and gid, and an empty
// supplementary group list (setgroups(0)), so it carries none of the
// runner's groups.
func (a *AgentUser) apply(cmd *exec.Cmd) {
	if a == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Credential = &syscall.Credential{Uid: a.UID, Gid: a.GID, Groups: []uint32{}}
}

// checkSharedDir checks a directory of the agent home the runner shares
// through a group: owned by this process's user, group gid, setgid (new run
// dirs and files take the group), no access for others, and when perm is
// not 0 exactly that permission (2750 is perm 0o750).
func checkSharedDir(dir string, gid uint32, perm os.FileMode) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.IsDir():
		return fmt.Errorf("%s is not a directory", dir)
	case !ok:
		return fmt.Errorf("%s: no owner information", dir)
	case int(st.Uid) != os.Geteuid():
		return fmt.Errorf("%s belongs to uid %d, not to the runner (uid %d)", dir, st.Uid, os.Geteuid())
	case st.Gid != gid || fi.Mode()&os.ModeSetgid == 0 || fi.Mode().Perm()&0o007 != 0:
		return fmt.Errorf("%s must be group %d, setgid, no access for others (is group %d, mode %s)", dir, gid, st.Gid, fi.Mode())
	case perm != 0 && fi.Mode().Perm() != perm:
		return fmt.Errorf("%s must be mode 2%o (is %s)", dir, perm, fi.Mode())
	}
	return nil
}
