package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// serveLockName is the file in the data dir a running serve holds locked.
const serveLockName = "serve.lock"

// lockServe takes the data dir's serve lock (flock, released when the
// process exits). One serve per data dir: the port bind did that alone, but a
// headless serve opens no port.
func lockServe(dataDir string) (release func(), err error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("serve lock: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dataDir, serveLockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("serve lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another baton serve is running on %s", dataDir)
		}
		return nil, fmt.Errorf("serve lock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
