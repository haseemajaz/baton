// Package alerts keeps the current operational problems of the host (a failed unit,
// a full disk, an old backup). Every change is recorded as an event, sent through the
// notifier when there is one, and kept in the ops_alerts table while it lasts, so the
// UI's health strip shows it until a healthy check clears it.
package alerts

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"baton/internal/events"
	"baton/internal/notify"
	"baton/internal/state"
)

// Event kinds recorded in the events table.
const (
	KindAlert   = "alert"
	KindCleared = "alert-cleared"
)

// maxMessage bounds a stored message, in runes.
const maxMessage = 300

// Alert is one current problem.
type Alert struct {
	Name    string
	Message string
	Since   time.Time
}

// Service raises and clears alerts. Send is optional (nil = record only);
// a failing Send never fails a call: it is logged.
type Service struct {
	DB   *state.DB
	Send notify.Sender
	Now  func() time.Time
	Log  *slog.Logger
	// Throttle (optional) limits the notifications of an alert that could not be
	// recorded; a recorded alert is sent every time Report is called.
	Throttle *Throttle
}

func (s Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// Report records a problem: the row is created, or its message updated (Since
// stays), an event is recorded and the notifier is called, every time. The
// notification is sent even when recording fails (a full disk or a broken database is
// exactly when the owner must hear of it, and DB may be nil), at most once per Throttle
// period for that name; the returned error then joins what could not be recorded.
func (s Service) Report(name, message string) error {
	name, message = clean(name), clean(message)
	if name == "" {
		return errors.New("alert: a name is required")
	}
	var errs []error
	if s.DB == nil {
		errs = append(errs, errors.New("alert not recorded: no database"))
	} else {
		now := s.now().Unix()
		if _, err := s.DB.Exec(`INSERT INTO ops_alerts (name, message, since, updated) VALUES (?, ?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET message = excluded.message, updated = excluded.updated`, name, message, now, now); err != nil {
			errs = append(errs, fmt.Errorf("record alert: %w", err))
		} else if err := events.Record(s.DB, KindAlert, "", name+": "+message); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 || s.Throttle.Allow(name) {
		s.notify("Baton problem", message)
	}
	return errors.Join(errs...)
}

// Resolve clears a problem. It reports whether there was one; only then an
// event is recorded and the notifier called ("recovered"), so a healthy check
// that finds nothing to clear is silent.
func (s Service) Resolve(name, message string) (bool, error) {
	name, message = clean(name), clean(message)
	res, err := s.DB.Exec(`DELETE FROM ops_alerts WHERE name = ?`, name)
	if err != nil {
		return false, fmt.Errorf("clear alert: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if err := events.Record(s.DB, KindCleared, "", name+": "+message); err != nil {
		return true, err
	}
	s.notify("Baton recovered", message)
	return true, nil
}

func (s Service) notify(title, body string) {
	if s.Send == nil {
		return
	}
	if err := s.Send.Send(title, body); err != nil {
		s.log().Warn("alert: notification not sent (the alert is recorded)", "err", err)
	}
}

// Active returns the current problems, oldest first.
func Active(db *state.DB) ([]Alert, error) {
	rows, err := db.Query(`SELECT name, message, since FROM ops_alerts ORDER BY since, name`)
	if err != nil {
		return nil, fmt.Errorf("list alerts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Alert
	for rows.Next() {
		var a Alert
		var since int64
		if err := rows.Scan(&a.Name, &a.Message, &since); err != nil {
			return nil, fmt.Errorf("scan alert: %w", err)
		}
		a.Since = time.Unix(since, 0)
		out = append(out, a)
	}
	return out, rows.Err()
}

// clean flattens whitespace, drops control characters and cuts the text.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxMessage {
		s = string(r[:maxMessage])
	}
	return s
}

// MacDroppedPrefix starts the name of the alert for a Mac whose outbox dropped items at its
// cap (named by device). Like a panic alert it leaves the strip by itself (baton health).
const MacDroppedPrefix = "mac-dropped:"

// MacSetupPrefix starts the name of the alert for a Mac that reports problems with its own setup; it
// lasts until the Mac reports none.
const MacSetupPrefix = "mac-setup:"

// PanicPrefix starts the name of an alert raised for a recovered panic
// (internal/safego). Nothing "recovers" such an alert, so health expires it.
const PanicPrefix = "panic:"

// PanicKey is the alert name for a recovered panic in the goroutine called name:
// its plain words only (a word with a digit is an id), lowercase and bounded, so the
// same place raises the same alert however many runs or loops there are.
func PanicKey(name string) string {
	var words []string
	for _, w := range strings.Fields(strings.ToLower(name)) {
		if strings.IndexFunc(w, func(r rune) bool { return r < 'a' || r > 'z' }) < 0 {
			words = append(words, w)
		}
	}
	k := strings.Join(words, "-")
	if len(k) > 40 {
		k = k[:40]
	}
	return PanicPrefix + strings.Trim(k, "-")
}

// ExpirePrefix deletes the alerts whose name starts with prefix and that were raised
// more than age ago, with an event, without a notification. It returns how many.
func ExpirePrefix(db *state.DB, prefix string, age time.Duration, now time.Time) (int, error) {
	list, err := Active(db)
	if err != nil {
		return 0, err
	}
	var n int
	var errs []error
	for _, a := range list {
		if !strings.HasPrefix(a.Name, prefix) || now.Sub(a.Since) <= age {
			continue
		}
		if _, err := db.Exec(`DELETE FROM ops_alerts WHERE name = ?`, a.Name); err != nil {
			errs = append(errs, err)
			continue
		}
		n++
		if err := events.Record(db, KindCleared, "", a.Name+": expired after "+age.String()); err != nil {
			errs = append(errs, err)
		}
	}
	return n, errors.Join(errs...)
}
