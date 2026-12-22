//go:build linux

package runner

import (
	"fmt"
	"syscall"
	"unsafe"
)

const (
	linuxCapabilityVersion3 = 0x20080522
	prCapAmbient            = 47
	prCapAmbientClearAll    = 4
)

type capHeader struct {
	version uint32
	pid     int32
}

type capData struct {
	effective, permitted, inheritable uint32
}

// DropInheritableCaps empties the inheritable and ambient capability sets
// of every thread. systemd gives the runner CAP_SETUID and CAP_SETGID as
// ambient capabilities (the only way for a non-root service); left there,
// every process it starts would keep them across execve, and an agent with
// CAP_SETUID could become any user. The permitted and effective sets stay:
// the runner needs them to start processes as the agent user, and a normal
// program executed after that change keeps none of them.
func DropInheritableCaps() error {
	hdr := capHeader{version: linuxCapabilityVersion3}
	var data [2]capData
	if _, _, e := syscall.RawSyscall(syscall.SYS_CAPGET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0); e != 0 {
		return fmt.Errorf("runner: capget: %w", e)
	}
	data[0].inheritable, data[1].inheritable = 0, 0
	hdr.pid = 0
	if _, _, e := syscall.AllThreadsSyscall(syscall.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0); e != 0 {
		return fmt.Errorf("runner: capset: %w", e)
	}
	if _, _, e := syscall.AllThreadsSyscall(syscall.SYS_PRCTL, prCapAmbient, prCapAmbientClearAll, 0); e != 0 {
		return fmt.Errorf("runner: clear ambient capabilities: %w", e)
	}
	return nil
}
