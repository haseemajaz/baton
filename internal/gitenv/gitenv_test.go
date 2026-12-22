package gitenv

import (
	"slices"
	"testing"
)

func TestClean(t *testing.T) {
	in := []string{"PATH=/bin", "GIT_DIR=.git", "GIT_INDEX_FILE=.git/index", "GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=remote.origin.pushurl", "GIT_WORK_TREE=/x", "HOME=/h"}
	got := Clean(in)
	want := []string{"PATH=/bin", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=remote.origin.pushurl", "HOME=/h"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
}
