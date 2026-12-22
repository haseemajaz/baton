package satellite

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"baton/internal/events"
	"baton/internal/settings"
	"baton/internal/state"
)

// keyEpoch is the settings key of the outbox epoch.
const keyEpoch = "sat_outbox_epoch"

// Sink receives what the Mac sends to the server (the Outbox). The
// Exporter feeds it from the local tables, so the ingest and agents code
// paths stay as they are in every role.
type Sink interface {
	Enqueue(kind string, payload any) error
}

// Outbox is the Mac's queue of items for the server (table sat_outbox). It
// survives restarts and downtime; rows leave only after the server stored
// them. A nil *Outbox accepts and drops everything.
type Outbox struct {
	DB  *state.DB
	Now func() time.Time
	// OnEnqueue runs after each enqueue (Client.Notify, for a prompt push).
	OnEnqueue func()
}

// Enqueue appends one item; a project's day totals replace the ones still queued for that day.
// Redaction happens when it is sent, with the
// project's upload setting at that time.
func (o *Outbox) Enqueue(kind string, payload any) error {
	if o == nil {
		return nil
	}
	if !batchKinds[kind] {
		return fmt.Errorf("outbox: unknown kind %q", kind)
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("outbox %s: %w", kind, err)
	}
	now := time.Now()
	if o.Now != nil {
		now = o.Now()
	}
	tx, err := o.DB.Begin()
	if err != nil {
		return fmt.Errorf("outbox %s: %w", kind, err)
	}
	defer func() { _ = tx.Rollback() }()
	// Delete and append, never update: the server drops a seq it has stored, and an ack of the old
	// row's seq (it may be on the wire) must not take the newer data with it.
	if kind == KindTotals {
		if _, err := tx.Exec(`DELETE FROM sat_outbox WHERE kind = ?
			AND json_extract(payload, '$.project_id') = json_extract(?, '$.project_id')
			AND json_extract(payload, '$.day') = json_extract(?, '$.day')`, kind, string(b), string(b)); err != nil {
			return fmt.Errorf("outbox %s: %w", kind, err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO sat_outbox (kind, payload, created) VALUES (?, ?, ?)`, kind, string(b), now.Unix()); err != nil {
		return fmt.Errorf("outbox %s: %w", kind, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("outbox %s: %w", kind, err)
	}
	if o.OnEnqueue != nil {
		o.OnEnqueue()
	}
	return nil
}

// Queued is one item for EnqueueAll.
type Queued struct {
	Kind    string
	Payload any
}

// EnqueueAll appends items in one transaction (a backfill chunk): all or
// none. Redaction happens when they are sent, as for Enqueue.
func (o *Outbox) EnqueueAll(items []Queued) error {
	if o == nil || len(items) == 0 {
		return nil
	}
	now := time.Now()
	if o.Now != nil {
		now = o.Now()
	}
	tx, err := o.DB.Begin()
	if err != nil {
		return fmt.Errorf("outbox: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, it := range items {
		if !batchKinds[it.Kind] {
			return fmt.Errorf("outbox: unknown kind %q", it.Kind)
		}
		b, err := json.Marshal(it.Payload)
		if err != nil {
			return fmt.Errorf("outbox %s: %w", it.Kind, err)
		}
		if _, err := tx.Exec(`INSERT INTO sat_outbox (kind, payload, created) VALUES (?, ?, ?)`, it.Kind, string(b), now.Unix()); err != nil {
			return fmt.Errorf("outbox %s: %w", it.Kind, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("outbox: %w", err)
	}
	if o.OnEnqueue != nil {
		o.OnEnqueue()
	}
	return nil
}

// DroppedPayload (kind dropped) says how many queued items the Mac's outbox dropped at its
// cap since the server last stored one of these: counts per kind, no project, no content.
type DroppedPayload struct {
	Dropped    int   `json:"dropped"`
	Usage      int   `json:"usage"`
	Session    int   `json:"session"`
	BrainEvent int   `json:"brain_event"`
	Since      int64 `json:"since"`
}

// droppable are the only kinds a full outbox may drop: history that has no other copy on the
// server but is the least costly to lose. A withdraw (a privacy promise: the server must forget
// a project) and the state snapshots (project, item, run, gate, spend, totals, plan_limit) are
// never dropped, however old; the queue may then stay above the cap, which is the right way round.
const droppable = `('usage', 'session', 'brain_event')`

// Cap drops the oldest droppable rows beyond max (max <= 0: no cap) and returns how many. The
// outbox normally drains as the server stores items; only a long outage (or a huge backfill)
// gets it past the cap, and then the oldest usage, session and brain-event items go, so a Mac
// that was away for weeks does not fill its disk or push gigabytes on return. The Mac's own
// state is untouched. A drop is recorded as an event on the Mac and queued as one small
// `dropped` item (counts only; further drops are merged into it under a new seq) so the server's
// health strip says that its numbers for this Mac have a gap.
func (o *Outbox) Cap(max int) (int64, error) {
	if o == nil || max <= 0 {
		return 0, nil
	}
	var total int
	if err := o.DB.QueryRow(`SELECT count(*) FROM sat_outbox`).Scan(&total); err != nil {
		return 0, fmt.Errorf("outbox cap: %w", err)
	}
	if total <= max {
		return 0, nil
	}
	now := time.Now()
	if o.Now != nil {
		now = o.Now()
	}
	tx, err := o.DB.Begin()
	if err != nil {
		return 0, fmt.Errorf("outbox cap: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	const oldest = `SELECT seq FROM sat_outbox WHERE kind IN ` + droppable + ` ORDER BY seq LIMIT ?`
	var d DroppedPayload
	rows, err := tx.Query(`SELECT kind, count(*) FROM sat_outbox WHERE seq IN (`+oldest+`) GROUP BY kind`, total-max)
	if err != nil {
		return 0, fmt.Errorf("outbox cap: %w", err)
	}
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("outbox cap: %w", err)
		}
		switch kind {
		case KindUsage:
			d.Usage = n
		case KindSession:
			d.Session = n
		case KindBrainEvent:
			d.BrainEvent = n
		}
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("outbox cap: %w", err)
	}
	d.Dropped = d.Usage + d.Session + d.BrainEvent
	if d.Dropped == 0 {
		return 0, nil // only items that must stay are queued
	}
	d.Since = now.Unix()
	thisTime := int64(d.Dropped)
	if _, err := tx.Exec(`DELETE FROM sat_outbox WHERE seq IN (`+oldest+`)`, total-max); err != nil {
		return 0, fmt.Errorf("outbox cap: %w", err)
	}
	// One pending notice at most: later drops are merged into a new one. It gets a new seq because
	// the server may have stored the queued one already (its ack was lost) and drops a known seq.
	var prev string
	switch err := tx.QueryRow(`SELECT payload FROM sat_outbox WHERE kind = ? ORDER BY seq DESC LIMIT 1`, KindDropped).Scan(&prev); {
	case err == nil:
		var p DroppedPayload
		if json.Unmarshal([]byte(prev), &p) == nil {
			d.Usage += p.Usage
			d.Session += p.Session
			d.BrainEvent += p.BrainEvent
			d.Dropped += p.Dropped
			if p.Since > 0 {
				d.Since = p.Since
			}
		}
		if _, err := tx.Exec(`DELETE FROM sat_outbox WHERE kind = ?`, KindDropped); err != nil {
			return 0, fmt.Errorf("outbox cap: %w", err)
		}
	case !errors.Is(err, sql.ErrNoRows):
		return 0, fmt.Errorf("outbox cap: %w", err)
	}
	b, err := json.Marshal(d)
	if err != nil {
		return 0, fmt.Errorf("outbox cap: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO sat_outbox (kind, payload, created) VALUES (?, ?, ?)`, KindDropped, string(b), now.Unix()); err != nil {
		return 0, fmt.Errorf("outbox cap: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("outbox cap: %w", err)
	}
	_ = events.Record(o.DB, "satellite", "", fmt.Sprintf("outbox over its cap of %d: dropped %d queued items (usage %d, sessions %d, brain events %d); they are not sent to the server",
		max, d.Dropped, d.Usage, d.Session, d.BrainEvent))
	return thisTime, nil
}

// Pending returns up to limit queued items, oldest first.
func (o *Outbox) Pending(limit int) ([]BatchItem, error) {
	rows, err := o.DB.Query(`SELECT seq, kind, payload FROM sat_outbox ORDER BY seq LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("outbox: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []BatchItem
	for rows.Next() {
		var it BatchItem
		var p string
		if err := rows.Scan(&it.Seq, &it.Kind, &p); err != nil {
			return nil, fmt.Errorf("outbox: %w", err)
		}
		it.Payload = json.RawMessage(p)
		out = append(out, it)
	}
	return out, rows.Err()
}

// Done removes the items up to and including seq (the server has them).
func (o *Outbox) Done(seq int64) error {
	if _, err := o.DB.Exec(`DELETE FROM sat_outbox WHERE seq <= ?`, seq); err != nil {
		return fmt.Errorf("outbox: %w", err)
	}
	return nil
}

// Epoch returns this database's outbox epoch (Batch.Epoch), creating it on
// first use: a random id, so a fresh database never reuses an old one.
func (o *Outbox) Epoch() (string, error) {
	if v := settings.Get(o.DB, keyEpoch, ""); v != "" {
		return v, nil
	}
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("outbox epoch: %w", err)
	}
	v := hex.EncodeToString(b)
	if err := settings.Set(o.DB, keyEpoch, v); err != nil {
		return "", fmt.Errorf("outbox epoch: %w", err)
	}
	return v, nil
}

// Len is the number of queued items.
func (o *Outbox) Len() (int, error) {
	var n int
	if err := o.DB.QueryRow(`SELECT COUNT(*) FROM sat_outbox`).Scan(&n); err != nil {
		return 0, fmt.Errorf("outbox: %w", err)
	}
	return n, nil
}
