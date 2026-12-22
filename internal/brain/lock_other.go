//go:build !unix

package brain

import "errors"

// lockFile is unsupported off unix: the brain's locking is flock-based, so writing without it
// would not be safe against the brain MCP server.
func lockFile(string) (func(), error) {
	return nil, errors.New("brain: vault writes need flock (unix only)")
}
