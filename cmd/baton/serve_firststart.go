package main

import (
	"fmt"
	"log/slog"

	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/settings"
	"baton/internal/state"
)

// newInstallPauseNote is shown beside "paused" until the owner presses Resume.
const newInstallPauseNote = "new install: check budgets in Setup, then Resume"

// firstStart runs once per new state database (state.Open leaves the row state.KeyFreshInstall in a
// database it created; the database of an existing install never has it). A new local install with
// no `[dispatch] enabled` in config.toml starts with the dispatcher paused, so that nothing spends
// money with the built-in budgets until the owner has looked at them and pressed Resume. An owner
// who wrote `enabled` (true or false) already decided, and the other roles are set up by hand.
// The row is removed either way, so a later start never pauses again.
func firstStart(e *env, log *slog.Logger) error {
	if settings.Get(e.db, state.KeyFreshInstall, "") == "" {
		return nil
	}
	local := e.cfg.Role == "" || e.cfg.Role == config.RoleLocal
	if local && !e.cfg.DispatchEnabledSet {
		if err := settings.PauseDispatchWithNote(e.db, newInstallPauseNote); err != nil {
			return fmt.Errorf("first start: %w", err)
		}
		_ = events.Record(e.db, "backlog", "", "dispatcher paused: "+newInstallPauseNote)
		log.Info("new install: the dispatcher starts paused until you check the budgets (Setup) and press Resume")
	}
	return settings.Delete(e.db, state.KeyFreshInstall)
}
