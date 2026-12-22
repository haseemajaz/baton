package gitsync

import (
	"errors"
	"fmt"
	"strings"

	"baton/internal/state"
)

// DefaultBase is the base branch of every repo Baton creates and of every
// server-homed project from before base branches were stored.
const DefaultBase = "main"

// BaseBranch is the base branch recorded for a server-homed project
// (project_home.base_branch): the branch the clone stays on, every run branch
// starts from, Merge lands on and bookkeeping commits go to. "" when the
// project has no home row (or it cannot be read): callers then go by the
// clone's checked-out branch, as before T-49.
func BaseBranch(db *state.DB, projectID string) string {
	var b string
	if err := db.QueryRow(`SELECT base_branch FROM project_home WHERE project_id = ?`, projectID).Scan(&b); err != nil {
		return ""
	}
	return b
}

// ValidBaseBranch refuses a branch name that git would read as an option or
// that is not a plain branch name, and a baton/ name (those are agent branches).
func ValidBaseBranch(b string) error {
	switch {
	case b == "":
		return errors.New("gitsync: the repo reports no default branch")
	case strings.HasPrefix(b, "-"), strings.HasPrefix(b, "/"), strings.HasSuffix(b, "/"), strings.HasSuffix(b, ".lock"),
		strings.Contains(b, ".."), strings.Contains(b, "//"), strings.Contains(b, "@{"), b == "@",
		strings.ContainsAny(b, " ~^:?*[\\\x00\x7f") || strings.ContainsFunc(b, func(r rune) bool { return r < 0x20 }):
		return fmt.Errorf("gitsync: %q is not a usable branch name", b)
	case strings.HasPrefix(b, "baton/"):
		return fmt.Errorf("gitsync: %q is an agent branch name and cannot be a base branch", b)
	}
	return nil
}
