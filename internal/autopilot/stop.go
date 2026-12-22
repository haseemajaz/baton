package autopilot

import (
	"fmt"

	"baton/internal/events"
	"baton/internal/settings"
	"baton/internal/state"
)

// The kill switch. "Stop all" in the browser and /stop in Telegram set autopilot_off and pause the
// dispatcher (the caller also cancels the running runs, Dispatcher.StopAll). While autopilot_off is
// set nothing automatic starts or lands: Telegram's /run, auto-merge, routines and the dispatcher's
// own start of tasks all refuse; only the owner's Run in the browser works. Stopping removes authority,
// so it needs no passkey; resuming the autopilot gives authority back and needs a passkey session.

// Off reports whether the kill switch is set.
func Off(db *state.DB) bool {
	return settings.Bool(db, settings.KeyAutopilotOff, false)
}

// Stop sets the kill switch and pauses the dispatcher. byTelegram marks a pause that Telegram's
// /resume may undo (when the dispatcher was not paused already: a pause of the owner's stays his).
func Stop(db *state.DB, who string, byTelegram bool) error {
	if err := settings.Set(db, settings.KeyAutopilotOff, "true"); err != nil {
		return err
	}
	if !settings.Bool(db, settings.KeyDispatchPaused, false) {
		if err := settings.Set(db, settings.KeyDispatchPaused, "true"); err != nil {
			return err
		}
		if byTelegram {
			if err := settings.Set(db, settings.KeyTelegramPaused, "true"); err != nil {
				return err
			}
		}
	}
	if !byTelegram {
		// a Stop all from the browser makes the pause the owner's own, whoever paused before: Telegram's
		// /resume must not lift it
		if err := settings.Set(db, settings.KeyTelegramPaused, "false"); err != nil {
			return err
		}
	}
	_ = events.Record(db, "autopilot", "", fmt.Sprintf("STOP ALL by %s: autopilot off, dispatcher paused, running runs cancelled", who))
	return nil
}

// Resume clears the kill switch and the dispatcher pause (passkey session; the caller checks).
func Resume(db *state.DB, who string) error {
	if err := settings.Set(db, settings.KeyAutopilotOff, "false"); err != nil {
		return err
	}
	if err := settings.SetDispatchPaused(db, false); err != nil {
		return err
	}
	_ = settings.Set(db, settings.KeyTelegramPaused, "false")
	_ = events.Record(db, "autopilot", "", fmt.Sprintf("autopilot resumed by %s (kill switch cleared, dispatcher resumed)", who))
	return nil
}
