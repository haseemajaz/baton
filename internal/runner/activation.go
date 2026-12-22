package runner

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
)

// listenFDsStart is the first fd systemd passes (SD_LISTEN_FDS_START).
const listenFDsStart = 3

// Activated returns the listening socket systemd passed to this process
// (baton-runner.socket: root-owned /run/baton-runner.sock, mode 0660, group
// baton), or ok false when the runner was not socket-activated. The
// LISTEN_* variables are removed from the environment either way, so no
// child sees them. The socket file is systemd's: closing the listener never
// removes it.
func Activated() (*net.UnixListener, bool, error) {
	ln, ok, err := activated(os.Getenv, os.Getpid(), listenFDsStart)
	for _, k := range []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"} {
		_ = os.Unsetenv(k)
	}
	return ln, ok, err
}

// activated implements sd_listen_fds for exactly one unix stream socket at
// fd first.
func activated(getenv func(string) string, pid, first int) (*net.UnixListener, bool, error) {
	lpid, lfds := getenv("LISTEN_PID"), getenv("LISTEN_FDS")
	if lpid == "" && lfds == "" {
		return nil, false, nil
	}
	if p, err := strconv.Atoi(lpid); err != nil || p != pid {
		return nil, false, nil // meant for another process
	}
	if n, err := strconv.Atoi(lfds); err != nil || n != 1 {
		return nil, false, fmt.Errorf("runner: socket activation passed LISTEN_FDS=%q, want exactly one socket", lfds)
	}
	f := os.NewFile(uintptr(first), "baton-runner.socket")
	if f == nil {
		return nil, false, errors.New("runner: socket activation: no fd 3")
	}
	defer func() { _ = f.Close() }() // FileListener holds its own dup
	ln, err := net.FileListener(f)
	if err != nil {
		return nil, false, fmt.Errorf("runner: socket activation: %w", err)
	}
	ul, ok := ln.(*net.UnixListener)
	if !ok {
		_ = ln.Close()
		return nil, false, errors.New("runner: socket activation passed a socket that is not a unix stream socket")
	}
	ul.SetUnlinkOnClose(false)
	return ul, true, nil
}
