// Package gitenv removes repository-local git variables from an environment.
//
// Inside a git hook, git exports variables such as GIT_DIR and GIT_INDEX_FILE
// that point at the repository being committed. A child process that runs git
// against another repository (a test fixture, a dispatcher worktree) inherits
// them and fails or, worse, touches the wrong repository.
package gitenv

import (
	"os"
	"strings"
)

// local are the variables `git rev-parse --local-env-vars` lists, minus the
// GIT_CONFIG_* family, which carries deliberate settings (the push guard).
var local = map[string]bool{
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	"GIT_OBJECT_DIRECTORY":             true,
	"GIT_DIR":                          true,
	"GIT_WORK_TREE":                    true,
	"GIT_IMPLICIT_WORK_TREE":           true,
	"GIT_GRAFT_FILE":                   true,
	"GIT_INDEX_FILE":                   true,
	"GIT_NO_REPLACE_OBJECTS":           true,
	"GIT_REPLACE_REF_BASE":             true,
	"GIT_PREFIX":                       true,
	"GIT_SHALLOW_FILE":                 true,
	"GIT_COMMON_DIR":                   true,
}

// Clean returns env without repository-local git variables.
func Clean(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !local[k] {
			out = append(out, kv)
		}
	}
	return out
}

// Environ is Clean(os.Environ()).
func Environ() []string { return Clean(os.Environ()) }
