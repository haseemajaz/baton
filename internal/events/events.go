// Package events keeps baton's activity log. New events are fanned out to
// in-process subscribers as a wake-up hint; readers that must see events from
// other processes tail the table with After.
package events

import (
	"fmt"
	"sync"
	"time"

	"baton/internal/state"
)

// Buffer is the per-subscriber channel capacity. When it is full, further
// events for that subscriber are dropped instead of blocking Record.
const Buffer = 64

// Event is one row of the events table. TS has second precision.
type Event struct {
	ID        int64
	TS        time.Time
	Kind      string
	ProjectID string
	Text      string
}

// Record stores an event and publishes it to current subscribers.
func Record(db *state.DB, kind, projectID, text string) error {
	ts := time.Now().Truncate(time.Second)
	res, err := db.Exec(`INSERT INTO events (ts, kind, project_id, text) VALUES (?, ?, ?, ?)`,
		ts.Unix(), kind, projectID, text)
	if err != nil {
		return fmt.Errorf("record event: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("record event id: %w", err)
	}
	publish(Event{ID: id, TS: time.Unix(ts.Unix(), 0), Kind: kind, ProjectID: projectID, Text: text})
	return nil
}

// List returns events at or after since, newest first. limit <= 0 means no limit.
func List(db *state.DB, since time.Time, limit int) ([]Event, error) {
	q := `SELECT id, ts, kind, project_id, text FROM events WHERE ts >= ? ORDER BY ts DESC, id DESC`
	args := []any{since.Unix()}
	if since.IsZero() {
		args[0] = int64(0)
	}
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	return query(db, q, args...)
}

// After returns events with id > afterID in id order. limit <= 0 means no
// limit. Other processes (baton mcp, the CLI, hooks, jobs) write to the same
// table, so tailing by id sees their events too.
func After(db *state.DB, afterID int64, limit int) ([]Event, error) {
	q := `SELECT id, ts, kind, project_id, text FROM events WHERE id > ? ORDER BY id`
	args := []any{afterID}
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	return query(db, q, args...)
}

// MaxID returns the largest event id, or 0 when there are none.
func MaxID(db *state.DB) (int64, error) {
	var id int64
	if err := db.QueryRow(`SELECT coalesce(max(id), 0) FROM events`).Scan(&id); err != nil {
		return 0, fmt.Errorf("max event id: %w", err)
	}
	return id, nil
}

func query(db *state.DB, q string, args ...any) ([]Event, error) {
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Event
	for rows.Next() {
		var e Event
		var ts int64
		if err := rows.Scan(&e.ID, &ts, &e.Kind, &e.ProjectID, &e.Text); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		e.TS = time.Unix(ts, 0)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	return out, nil
}

var hub = struct {
	sync.Mutex
	subs map[chan Event]struct{}
}{subs: map[chan Event]struct{}{}}

// Subscribe returns a channel receiving events recorded from now on and a
// cancel func that unsubscribes and closes the channel. Cancel is idempotent
// and safe to call concurrently.
func Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, Buffer)
	hub.Lock()
	hub.subs[ch] = struct{}{}
	hub.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			hub.Lock()
			delete(hub.subs, ch)
			close(ch)
			hub.Unlock()
		})
	}
}

// publish sends e to every subscriber without blocking. Holding the lock
// while sending guarantees no send on a channel that cancel has closed.
func publish(e Event) {
	hub.Lock()
	defer hub.Unlock()
	for ch := range hub.subs {
		select {
		case ch <- e:
		default: // slow subscriber: drop
		}
	}
}
