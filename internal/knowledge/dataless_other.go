//go:build !darwin

package knowledge

import "io/fs"

// Dataless reports whether fi is a file whose content is not stored locally. Only macOS (iCloud
// Drive) has such files; elsewhere it is always false.
func Dataless(fs.FileInfo) bool { return false }
