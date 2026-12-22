package runner

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// listenerFD listens on a temp unix socket and returns its path and a dup
// of the listening fd, as systemd hands one to a socket-activated service.
func listenerFD(t *testing.T) (string, int) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "bact")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	f, err := ln.File()
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	t.Cleanup(func() { _ = f.Close() })
	return path, int(f.Fd())
}

func TestActivated(t *testing.T) {
	pid := os.Getpid()
	env := func(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }

	path, fd := listenerFD(t)
	ln, ok, err := activated(env(map[string]string{"LISTEN_PID": strconv.Itoa(pid), "LISTEN_FDS": "1"}), pid, fd)
	if err != nil || !ok {
		t.Fatalf("activated = %v, %v", ok, err)
	}
	go func() {
		if c, err := ln.AcceptUnix(); err == nil {
			_ = c.Close()
		}
	}()
	var d net.Dialer
	c, err := d.DialContext(context.Background(), "unix", path)
	if err != nil {
		t.Fatalf("dial the activated socket: %v", err)
	}
	_ = c.Close()
	_ = ln.Close()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("closing the runner removed systemd's socket: %v", err)
	}

	for _, tc := range []struct {
		name    string
		env     map[string]string
		ok, bad bool
	}{
		{"not started by systemd", map[string]string{}, false, false},
		{"another process's sockets", map[string]string{"LISTEN_PID": "1", "LISTEN_FDS": "1"}, false, false},
		{"two sockets", map[string]string{"LISTEN_PID": strconv.Itoa(pid), "LISTEN_FDS": "2"}, false, true},
		{"garbage", map[string]string{"LISTEN_PID": strconv.Itoa(pid), "LISTEN_FDS": "x"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, fd := listenerFD(t)
			ln, ok, err := activated(env(tc.env), pid, fd)
			if ok != tc.ok || (err != nil) != tc.bad {
				t.Fatalf("activated = %v, %v", ok, err)
			}
			if ln != nil {
				_ = ln.Close()
			}
		})
	}

	t.Run("not a socket", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "x")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		if _, ok, err := activated(env(map[string]string{"LISTEN_PID": strconv.Itoa(pid), "LISTEN_FDS": "1"}), pid, int(f.Fd())); ok || err == nil {
			t.Fatalf("a regular file accepted as the socket: %v %v", ok, err)
		}
	})
}
