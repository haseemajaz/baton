package engines

import (
	"bytes"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// openPTY opens a pseudo-terminal pair through /dev/ptmx (posix_openpt,
// grantpt, unlockpt and ptsname as ioctls; no cgo).
func openPTY() (*ptyPair, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	fd := int(master.Fd())
	fail := func(what string, err error) (*ptyPair, error) {
		_ = master.Close()
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYGRANT, 0); err != nil {
		return fail("grantpt", err)
	}
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYUNLK, 0); err != nil {
		return fail("unlockpt", err)
	}
	var name [128]byte
	// No libSystem wrapper of x/sys takes a buffer for TIOCPTYGNAME
	// (ptsname); the raw ioctl is what libc's ptsname does.
	//nolint:staticcheck // see above
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0]))); e != 0 {
		return fail("ptsname", e)
	}
	path := string(name[:bytes.IndexByte(name[:], 0)])
	slave, err := os.OpenFile(path, os.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fail("open "+path, err)
	}
	if err := setupSlave(int(slave.Fd()), unix.TIOCGETA, unix.TIOCSETA); err != nil {
		_ = slave.Close()
		return fail("terminal settings", err)
	}
	return &ptyPair{master: master, slave: slave}, nil
}
