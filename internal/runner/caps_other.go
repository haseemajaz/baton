//go:build !linux

package runner

// DropInheritableCaps is Linux only (capabilities); elsewhere a no-op.
func DropInheritableCaps() error { return nil }
