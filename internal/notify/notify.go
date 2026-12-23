// Package notify shows macOS notifications (session waiting for approval, review ready) through
// osascript. Notifications are best effort: callers log the error and carry on.
package notify

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/settings"
	"baton/internal/state"
)

// ErrNoNotifier says this computer has no desktop notifier (no osascript: Linux).
var ErrNoNotifier = errors.New("no desktop notifier (osascript not found)")

// goos is runtime.GOOS; a test sets it.
var goos = runtime.GOOS

// Desktop is Send for a Baton that runs on a person's computer. Off macOS there is no desktop
// notifier, and it does nothing and returns nil, so a local Baton on Linux does not log a failure
// for every notification. On macOS a missing osascript stays an error: it is there on every Mac, so
// its absence is a broken system worth a log line.
func Desktop(title, body string) error {
	err := Send(title, body)
	if err != nil && goos != "darwin" && errors.Is(err, ErrNoNotifier) {
		return nil
	}
	return err
}

// MaxRunes is the longest title or body a notification shows.
const MaxRunes = maxRunes

// HasDesktop reports that this computer has a desktop notifier.
func HasDesktop() bool {
	_, err := exec.LookPath("osascript")
	return err == nil
}

const (
	maxRunes = 200
	timeout  = 5 * time.Second
)

// Send shows a notification with title and body. Both are flattened to one line, cut to 200
// characters and escaped as AppleScript string literals, so they cannot end the string.
// Without osascript (Linux) it returns ErrNoNotifier; Desktop is the sender that treats that as
// "nothing to do".
func Send(title, body string) error {
	if _, err := exec.LookPath("osascript"); err != nil {
		return fmt.Errorf("notify: %w", ErrNoNotifier)
	}
	script := "display notification " + quote(body) + " with title " + quote(title)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "osascript", "-e", script).CombinedOutput()
	if err != nil {
		return fmt.Errorf("notify: osascript: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Enabled reports whether notifications are on: the UI setting "notify" when set to a boolean,
// else the config's dispatch.notify.
func Enabled(db *state.DB, cfg config.Config) bool {
	return settings.Bool(db, settings.KeyNotify, cfg.Dispatch.Notify)
}

// quote returns s as an AppleScript string literal: whitespace runs (newlines included) become one
// space, the text is cut to 200 runes, and backslashes and double quotes are escaped.
func quote(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxRunes {
		s = string(r[:maxRunes])
	}
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}
