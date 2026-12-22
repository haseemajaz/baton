//go:build linux || darwin

package engines

import "golang.org/x/sys/unix"

// setupSlave turns output post-processing and echo off (JSON lines stay
// JSON lines, the prompt is not echoed) and makes the terminal wide, so a
// CLI that checks for a TTY gets one without line wrapping.
func setupSlave(fd int, getReq, setReq uint) error {
	t, err := unix.IoctlGetTermios(fd, getReq)
	if err != nil {
		return err
	}
	t.Oflag &^= unix.OPOST
	t.Lflag &^= unix.ECHO | unix.ECHONL
	if err := unix.IoctlSetTermios(fd, setReq, t); err != nil {
		return err
	}
	return unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: 50, Col: 400})
}
