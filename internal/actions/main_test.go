package actions

import (
	"fmt"
	"os"
	"testing"

	"baton/internal/gitenv/gitenvtest"
)

// TestMain points HOME at a temp dir so lock files never land in the real
// ~/.local/share/baton.
func TestMain(m *testing.M) {
	gitenvtest.DropInjectedConfig()
	home, err := os.MkdirTemp("", "actions-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_ = os.Setenv("HOME", home)
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}
