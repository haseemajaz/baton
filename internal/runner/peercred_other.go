//go:build !linux && !darwin

package runner

import (
	"errors"
	"net"
)

// peerUID refuses every peer where the platform cannot name it.
func peerUID(*net.UnixConn) (int, error) {
	return -1, errors.New("peer credentials unsupported on this platform")
}
