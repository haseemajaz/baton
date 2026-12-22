//go:build darwin

package knowledge

import (
	"io/fs"
	"syscall"
)

// sfDataless is SF_DATALESS from <sys/stat.h>: the file's content is not on this machine (iCloud
// Drive evicted it) and reading it would download it.
const sfDataless = 0x40000000

// Dataless reports whether fi is a file whose content is not stored locally.
func Dataless(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Flags&sfDataless != 0
}
