package web

import (
	"fmt"
	"strings"
	"time"

	"baton/internal/agents"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/restrict"
	"baton/internal/state"
	"baton/internal/usage"
)

// liveSessionWindow covers sessions that may still change state, including
// the derived move to ended after agents.EndedAfter without activity.
const liveSessionWindow = agents.EndedAfter + 30*time.Minute

// liveBrainBatch bounds how many brain events one Sync mirrors.
const liveBrainBatch = 500

// liveBrainMaxAge: older brain events (history a satellite backfilled) are
// not mirrored as activity.
const liveBrainMaxAge = time.Hour

// Live turns agent session state changes and new brain_events rows into
// activity events, so the UI's SSE stream shows them: kind agent_state (only
// when a session's state changes) and kind brain with text "<op> <target>".
// The first Sync only records the current state (no flood after a restart).
// Not safe for concurrent use: call Sync from one goroutine.
type Live struct {
	DB     *state.DB
	Prices usage.Prices
	Now    func() time.Time
	// Notify is called when one of the owner's sessions starts waiting for an
	// approval; nil = no notifications.
	Notify func(title, body string)
	// Policy says which projects are not named in a notification (the zero value names none).
	Policy restrict.Policy

	primed  bool
	states  map[string]string
	brainID int64
}

func (l *Live) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// Sync records the changes since the previous call.
func (l *Live) Sync() error {
	if l.states == nil {
		l.states = map[string]string{}
	}
	list, err := agents.ListWith(l.DB, l.now(), liveSessionWindow, l.Prices)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(list))
	for _, a := range list {
		key := a.Tool + "/" + a.Session
		seen[key] = true
		prev, known := l.states[key]
		l.states[key] = a.State
		if !l.primed || (known && prev == a.State) || (!known && a.State == agents.StateEnded) {
			continue
		}
		_ = events.Record(l.DB, "agent_state", a.ProjectID, stateText(a))
		if a.State == agents.StateApproval && waitsForOwner(a) && l.Notify != nil {
			l.Notify("Agent waits for approval", l.waitText(a))
		}
	}
	for k := range l.states {
		if !seen[k] {
			delete(l.states, k)
		}
	}
	if err := l.mirrorBrain(); err != nil {
		return err
	}
	l.primed = true
	return nil
}

// waitText says which session waits. It leaves Baton (Telegram and the other channels), so a work
// project, a session of no known project and a text with a restricted term are not named.
func (l *Live) waitText(a agents.Session) string {
	text := strings.TrimSpace(fmt.Sprintf("%s: %s %s", a.Project, a.Tool, a.LastAction))
	p, err := projects.Get(l.DB, a.ProjectID)
	if a.ProjectID == "" || err != nil || l.Policy.Hidden(p.Profile, p.Name) || l.Policy.Mentions(text) {
		return "a " + a.Tool + " session: open Baton to see which one"
	}
	return text
}

// stateText is "<tool> <short session> <state>[: <last action>]".
func stateText(a agents.Session) string {
	short := a.Session
	if len(short) > 8 {
		short = short[:8]
	}
	t := fmt.Sprintf("%s %s %s", a.Tool, short, a.State)
	if a.LastAction != "" && (a.State == agents.StateWorking || a.State == agents.StateApproval) {
		t += ": " + a.LastAction
	}
	return t
}

// mirrorBrain records one activity event per new brain_events row, from any
// process (hooks via the spool, Codex, review, the CLI's decision hook).
func (l *Live) mirrorBrain() error {
	if !l.primed {
		return l.DB.QueryRow(`SELECT coalesce(max(id), 0) FROM brain_events`).Scan(&l.brainID)
	}
	rows, err := l.DB.Query(`SELECT id, ts, project_id, op, target FROM brain_events WHERE id > ? ORDER BY id LIMIT ?`, l.brainID, liveBrainBatch)
	if err != nil {
		return fmt.Errorf("brain events: %w", err)
	}
	type row struct {
		id, ts              int64
		project, op, target string
	}
	var batch []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.ts, &r.project, &r.op, &r.target); err != nil {
			_ = rows.Close()
			return fmt.Errorf("brain events: %w", err)
		}
		batch = append(batch, r)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return fmt.Errorf("brain events: %w", err)
	}
	oldest := l.now().Add(-liveBrainMaxAge).UnixMilli()
	for _, r := range batch {
		if r.ts >= oldest { // replayed history (a satellite backfill) is no live activity
			_ = events.Record(l.DB, "brain", r.project, strings.TrimSpace(r.op+" "+r.target))
		}
		l.brainID = r.id
	}
	return nil
}
