package schedule

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"baton/internal/notify"
	"baton/internal/state"
)

// ErrNotFound says there is no such pending reminder.
var ErrNotFound = errors.New("not found")

const (
	maxText    = 400
	maxPending = 200
	// Generic is all that leaves Baton for a reminder that concerns a hidden (work) project.
	Generic = "A reminder is due. Open Baton to read it."
)

// Reminder is one message to send the owner at a time.
type Reminder struct {
	ID      int64
	Project string // project id, "" = none
	Item    string // "T-5", "" = none
	Text    string
	Due     time.Time
	By      string
	// Failed says why the last send did not work; "" = none failed.
	Failed string
}

// ErrNoChannel refuses a reminder that nothing could deliver.
var ErrNoChannel = fmt.Errorf("%w: nothing can deliver a reminder here: set up Telegram or another notification channel in Setup (a local Baton needs macOS)", ErrInvalid)

// keptSent is how long a sent reminder stays listed: about a work project only its arrival is
// announced, so its text is read in Baton.
const keptSent = 7 * 24 * time.Hour

// Add stores r; its time must be ahead of now.
func Add(db *state.DB, r Reminder, now time.Time) (Reminder, error) {
	r.Text = strings.Join(strings.Fields(strings.Map(func(c rune) rune {
		if unicode.IsControl(c) && !unicode.IsSpace(c) {
			return -1
		}
		return c
	}, r.Text)), " ")
	if n := len([]rune(r.Text)); n == 0 || n > maxText {
		return r, fmt.Errorf("%w: a reminder is 1 to %d characters", ErrInvalid, maxText)
	}
	if !r.Due.After(now) || r.Due.Sub(now) > maxAhead {
		return r, fmt.Errorf("%w: a reminder is due later than now, at most a year ahead", ErrInvalid)
	}
	var pending int
	if err := db.QueryRow(`SELECT COUNT(*) FROM reminders WHERE sent_at = 0 AND cancelled_at = 0`).Scan(&pending); err != nil {
		return r, fmt.Errorf("add reminder: %w", err)
	}
	if pending >= maxPending {
		return r, fmt.Errorf("%w: %d reminders are waiting already", ErrInvalid, pending)
	}
	res, err := db.Exec(`INSERT INTO reminders (project_id, item_id, text, due_at, created_at, created_by) VALUES (?, ?, ?, ?, ?, ?)`,
		r.Project, r.Item, r.Text, r.Due.Unix(), now.Unix(), r.By)
	if err != nil {
		return r, fmt.Errorf("add reminder: %w", err)
	}
	r.ID, err = res.LastInsertId()
	return r, err
}

// Pending lists the reminders still to be sent, soonest first.
func Pending(db *state.DB) ([]Reminder, error) {
	return list(db, `WHERE sent_at = 0 AND cancelled_at = 0 ORDER BY due_at, id`)
}

// Sent lists the reminders that went out in the last week, latest due first.
func Sent(db *state.DB, now time.Time) ([]Reminder, error) {
	return list(db, `WHERE sent_at > ? ORDER BY due_at DESC, id DESC LIMIT 50`, now.Add(-keptSent).Unix())
}

func list(db *state.DB, where string, args ...any) ([]Reminder, error) {
	rows, err := db.Query(`SELECT id, project_id, item_id, text, due_at, created_by, failure FROM reminders `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("reminders: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Reminder
	for rows.Next() {
		var r Reminder
		var due int64
		if err := rows.Scan(&r.ID, &r.Project, &r.Item, &r.Text, &due, &r.By, &r.Failed); err != nil {
			return nil, fmt.Errorf("reminders: %w", err)
		}
		r.Due = time.Unix(due, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Cancel drops a reminder that was not sent yet.
func Cancel(db *state.DB, id int64, now time.Time) error {
	res, err := db.Exec(`UPDATE reminders SET cancelled_at = ? WHERE id = ? AND sent_at = 0 AND cancelled_at = 0`, now.Unix(), id)
	if err != nil {
		return fmt.Errorf("cancel reminder: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return fmt.Errorf("reminder %d: %w", id, ErrNotFound)
	}
	return nil
}

const (
	// lateAfter is how late a message may be before it says when it was due.
	lateAfter = 5 * time.Minute
	// A failed send is tried again after firstRetry, then after twice as long each time, up to lastRetry.
	firstRetry = 30 * time.Second
	lastRetry  = time.Hour
)

// Messenger sends due reminders. A reminder stays pending until Send succeeds.
type Messenger struct {
	DB   *state.DB
	Send func(title, body string) error
	// Hidden says that a reminder's text must not leave Baton; nil = none. It is asked about the
	// message as it would go out (Reminder.Text).
	Hidden func(Reminder) bool
	// Loc is the time zone a late message writes its due time in; nil = the host's.
	Loc *time.Location
	// MaxRunes is the longest message the channel shows in full; 0 = no limit.
	MaxRunes int
	Log      *slog.Logger

	// Kept in memory only, used by the one goroutine that delivers.
	wait map[int64]retry
	// sent holds reminders that went out but could not be marked: only the mark is tried again.
	sent map[int64]time.Time
}

type retry struct {
	next  time.Time
	delay time.Duration
}

// Deliver sends every reminder due at now.
func (m *Messenger) Deliver(now time.Time) {
	log := m.Log
	if log == nil {
		log = slog.Default()
	}
	if m.wait == nil {
		m.wait, m.sent = map[int64]retry{}, map[int64]time.Time{}
	}
	// Read all before sending: the database has one connection.
	due, err := list(m.DB, `WHERE sent_at = 0 AND cancelled_at = 0 AND due_at <= ? ORDER BY due_at, id`, now.Unix())
	if err != nil {
		log.Warn("reminders not read", "err", err)
		return
	}
	for _, r := range due {
		if at, ok := m.sent[r.ID]; ok {
			m.mark(log, r.ID, at)
			continue
		}
		w := m.wait[r.ID]
		if now.Before(w.next) {
			continue
		}
		if err := m.Send("Reminder", m.body(r, now)); err != nil {
			w.delay = min(max(2*w.delay, firstRetry), lastRetry)
			w.next = now.Add(w.delay)
			m.wait[r.ID] = w
			log.Warn("reminder not sent, will try again", "id", r.ID, "in", w.delay, "err", err)
			if _, err := m.DB.Exec(`UPDATE reminders SET failure = ? WHERE id = ?`, failure(err), r.ID); err != nil {
				log.Warn("reminder failure not recorded", "id", r.ID, "err", err)
			}
			continue
		}
		delete(m.wait, r.ID)
		m.mark(log, r.ID, now)
	}
}

func (m *Messenger) mark(log *slog.Logger, id int64, at time.Time) {
	if _, err := m.DB.Exec(`UPDATE reminders SET sent_at = ?, failure = '' WHERE id = ?`, at.Unix(), id); err != nil {
		m.sent[id] = at
		log.Warn("reminder sent but not marked", "id", id, "err", err)
		return
	}
	delete(m.sent, id)
}

// body is the message of r: its text (or only that one is due), when it was due if that is well
// past, cut to what the channel shows.
func (m *Messenger) body(r Reminder, now time.Time) string {
	text := r.Text
	if r.Item != "" && !strings.Contains(strings.ToUpper(text), r.Item) {
		text = r.Item + ": " + text
	}
	late := ""
	if now.Sub(r.Due) > lateAfter {
		loc := m.Loc
		if loc == nil {
			loc = time.Local
		}
		late = " (was due " + r.Due.In(loc).Format(Layout) + ")"
	}
	out := r
	out.Text = text + late
	if m.Hidden != nil && m.Hidden(out) {
		return Generic + late
	}
	const more = "... (the rest is in Baton)"
	if t := []rune(text); m.MaxRunes > 0 && len(t)+len(late) > m.MaxRunes {
		text = string(t[:max(0, m.MaxRunes-len(late)-len(more))]) + more
	}
	return text + late
}

// failure is why a send failed, in words that hold no address and no secret.
func failure(err error) string {
	switch {
	case unset(err):
		return "no notification channel is set up"
	case errors.Is(err, notify.ErrNoNotifier):
		return "this computer has no desktop notifier"
	}
	return "the notification could not be sent; Baton's log says why"
}

// unset reports that every channel asked is one that is not set up.
func unset(err error) bool {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range j.Unwrap() {
			if !unset(e) {
				return false
			}
		}
		return true
	}
	return errors.Is(err, notify.ErrNotSet)
}

// Loop delivers until ctx ends.
func (m *Messenger) Loop(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		m.Deliver(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
