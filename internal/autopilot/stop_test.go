package autopilot

import (
	"testing"

	"baton/internal/settings"
)

// m3: the pause a Stop all from the browser leaves is the owner's own: Telegram's /resume (which only
// clears a pause Telegram set) must not be able to lift it, even when Telegram had paused earlier.
func TestBrowserStopAllClearsTheTelegramPause(t *testing.T) {
	db := openDB(t)
	_ = settings.Set(db, settings.KeyDispatchPaused, "true")
	_ = settings.Set(db, settings.KeyTelegramPaused, "true") // /pause from Telegram
	if err := Stop(db, "alex@example.invalid", false); err != nil {
		t.Fatal(err)
	}
	if settings.Bool(db, settings.KeyTelegramPaused, false) || !settings.Bool(db, settings.KeyDispatchPaused, false) || !Off(db) {
		t.Fatalf("telegram_paused=%v paused=%v off=%v", settings.Bool(db, settings.KeyTelegramPaused, false), settings.Bool(db, settings.KeyDispatchPaused, false), Off(db))
	}
}

// /stop from Telegram keeps its pause marked as Telegram's (only when it set the pause itself).
func TestTelegramStopMarksItsPause(t *testing.T) {
	db := openDB(t)
	if err := Stop(db, "telegram", true); err != nil {
		t.Fatal(err)
	}
	if !settings.Bool(db, settings.KeyTelegramPaused, false) {
		t.Fatal("telegram's own pause not marked")
	}
	// a browser pause that was there first stays the owner's when Telegram stops
	db2 := openDB(t)
	_ = settings.Set(db2, settings.KeyDispatchPaused, "true")
	if err := Stop(db2, "telegram", true); err != nil {
		t.Fatal(err)
	}
	if settings.Bool(db2, settings.KeyTelegramPaused, false) {
		t.Fatal("telegram took over a pause of Alex's")
	}
}
