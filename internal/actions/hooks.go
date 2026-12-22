package actions

import (
	"fmt"

	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/projects"
)

// BrainDecisionHook appends an answered decision to the project's brain note
// (section "Decisions"). Projects without a linked note are skipped.
func BrainDecisionHook(v brain.Vault, now func() string) func(projects.Project, backlog.Item, string) error {
	return func(p projects.Project, it backlog.Item, answer string) error {
		if p.BrainNote == "" {
			return nil
		}
		line := fmt.Sprintf("- %s %s %s: %s (baton, %s)", now(), it.ID, it.Title, answer, p.Name)
		return v.AppendSection(p.BrainNote, "Decisions", line)
	}
}

// Chain runs hooks in order and returns the first error after running all.
func Chain(hooks ...func(projects.Project, backlog.Item, string) error) func(projects.Project, backlog.Item, string) error {
	return func(p projects.Project, it backlog.Item, a string) error {
		var first error
		for _, h := range hooks {
			if h == nil {
				continue
			}
			if err := h(p, it, a); err != nil && first == nil {
				first = err
			}
		}
		return first
	}
}
