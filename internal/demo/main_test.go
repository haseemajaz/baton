package demo

import (
	"os"
	"testing"

	"baton/internal/gitenv/gitenvtest"
)

func TestMain(m *testing.M) {
	gitenvtest.DropInjectedConfig()
	os.Exit(m.Run())
}
