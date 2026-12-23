// Package gitenvtest prepares the process environment of test programs that run git. Only tests
// import it.
package gitenvtest

import (
	"os"
	"strings"
)

// DropInjectedConfig removes git configuration inherited through GIT_CONFIG_* variables. An agent's
// tests run with the push guard set there (remote.<name>.pushurl), which also blocks pushes to the
// tests' own temporary repositories. Call it in TestMain; the agent's environment keeps the guard.
func DropInjectedConfig() {
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "GIT_CONFIG_COUNT" || k == "GIT_CONFIG_PARAMETERS" || strings.HasPrefix(k, "GIT_CONFIG_KEY_") || strings.HasPrefix(k, "GIT_CONFIG_VALUE_") {
			_ = os.Unsetenv(k)
		}
	}
}
