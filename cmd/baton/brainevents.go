package main

import (
	"strings"

	"baton/internal/agents"
	"baton/internal/backlog"
	"baton/internal/projects"
	"baton/internal/retro"
	"baton/internal/state"
)

// Baton's own vault writes are recorded as brain events of origin baton so
// the Brain feed (and the SSE `brain` events of baton serve) show them next
// to the sessions' brain use. Recording is best effort: it never fails the
// write it describes.

// recordDecisionWrite wraps the decision brain hook (actions.BrainDecisionHook):
// a successful append to the project's note becomes a brain write event.
func recordDecisionWrite(db *state.DB, hook func(projects.Project, backlog.Item, string) error) func(projects.Project, backlog.Item, string) error {
	return func(p projects.Project, it backlog.Item, answer string) error {
		err := hook(p, it, answer)
		if err == nil && p.BrainNote != "" {
			_ = agents.RecordBrainEvent(db, agents.BrainEvent{Tool: "baton", ProjectID: p.ID, Op: "write", Target: p.BrainNote, Origin: "baton"})
		}
		return err
	}
}

// recordRetroWrites records the retro's lessons append and its log line once
// the retro wrote the brain without error (a failed write may be partial, so
// nothing is claimed then).
func recordRetroWrites(db *state.DB, vaultRoot string, r retro.Report) {
	if r.Path == "" || r.BrainErr != nil || strings.TrimSpace(vaultRoot) == "" {
		return
	}
	if len(r.Lessons) > 0 {
		_ = agents.RecordBrainEvent(db, agents.BrainEvent{Tool: "baton", Op: "write", Target: retro.LessonsNote, Origin: "baton"})
	}
	_ = agents.RecordBrainEvent(db, agents.BrainEvent{Tool: "baton", Op: "log", Origin: "baton"})
}
