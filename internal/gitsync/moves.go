package gitsync

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"baton/internal/events"
	"baton/internal/state"
)

// PendingMoveTTL is how long a home move a Mac announced (and has not finished)
// blocks the same repo: after it the row is stale and an adoption or a new move
// replaces it. A move is announced, pushed and cloned within minutes; a row
// older than this is a move that died half-way.
const PendingMoveTTL = time.Hour

// MoveCloneTimeout bounds the server's clone of a moved repo (the satellite
// handler's context). CloneWindow is how long a move marked as cloning counts as
// really cloning: the timeout plus a margin. After it the mark is stale (a
// process that died mid-clone) and the move can be cancelled again.
const (
	MoveCloneTimeout = 5 * time.Minute
	CloneWindow      = MoveCloneTimeout + 2*time.Minute
)

// PendingMove is a home move announced by a Mac and not yet cloned.
type PendingMove struct {
	Key     string    `json:"key"`
	Device  string    `json:"device"`
	LocalID string    `json:"local_id"`
	Base    string    `json:"base_branch"`
	Created time.Time `json:"created"`
	// Stale: older than PendingMoveTTL; an adoption or a new move replaces it.
	Stale bool `json:"stale"`
	// Cloning: the server is cloning the repo right now (it marks the move before it starts).
	// Such a move cannot be cancelled; the mark expires after CloneWindow.
	Cloning bool `json:"cloning"`
}

// ListPendingMoves returns the pending home moves, oldest first.
func ListPendingMoves(db *state.DB, now time.Time) ([]PendingMove, error) {
	rows, err := db.Query(`SELECT key, device, local_id, base_branch, created, cloning_at FROM home_moves ORDER BY created, key`)
	if err != nil {
		return nil, fmt.Errorf("gitsync: pending moves: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []PendingMove{}
	for rows.Next() {
		var m PendingMove
		var created, cloning int64
		if err := rows.Scan(&m.Key, &m.Device, &m.LocalID, &m.Base, &created, &cloning); err != nil {
			return nil, err
		}
		m.Created = time.Unix(created, 0)
		m.Stale = now.Sub(m.Created) > PendingMoveTTL
		m.Cloning = cloning > 0 && now.Sub(time.Unix(cloning, 0)) <= CloneWindow
		out = append(out, m)
	}
	return out, rows.Err()
}

// ErrNoPendingMove: nothing matches the reference.
var ErrNoPendingMove = errors.New("no pending home move matches")

// ErrMoveCloning: the move cannot be cancelled while the server clones its repo.
var ErrMoveCloning = errors.New("the server is cloning it now; try again in a few minutes")

// MarkCloning marks the pending move of key from device as being cloned (now) before the clone starts, or
// clears the mark (cloning false) when the clone ended without binding. It reports whether the move
// exists: a false means it was removed meanwhile and the clone must not start.
func MarkCloning(db *state.DB, key, device string, cloning bool, now time.Time) (bool, error) {
	at := int64(0)
	if cloning {
		at = now.Unix()
	}
	res, err := db.Exec(`UPDATE home_moves SET cloning_at = ? WHERE key = ? AND device = ?`, at, key, device)
	if err != nil {
		return false, fmt.Errorf("gitsync: mark %s cloning: %w", key, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// CancelMove removes a pending home move: ref is its key (owner/repo, any
// case), its repo name or the Mac's project id (local_id) when that names
// exactly one. Nothing else is touched: a Mac that is still mid-move gets "no
// home move" from the server on its next clone call and says so. The removal is
// audited with who asked (the preview of the moves list is not).
func CancelMove(db *state.DB, ref, who string, now time.Time) (PendingMove, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return PendingMove{}, fmt.Errorf("%w: give the repo (owner/name) or the Mac project", ErrNoPendingMove)
	}
	moves, err := ListPendingMoves(db, now)
	if err != nil {
		return PendingMove{}, err
	}
	var hit []PendingMove
	for _, m := range moves {
		_, name, _ := strings.Cut(m.Key, "/")
		if strings.EqualFold(m.Key, ref) || (!strings.Contains(ref, "/") && (strings.EqualFold(name, ref) || strings.EqualFold(m.LocalID, ref))) {
			hit = append(hit, m)
		}
	}
	switch len(hit) {
	case 0:
		return PendingMove{}, fmt.Errorf("%w %q", ErrNoPendingMove, cut(ref, 80))
	case 1:
	default:
		keys := make([]string, len(hit))
		for i, m := range hit {
			keys[i] = m.Key
		}
		return PendingMove{}, fmt.Errorf("%q matches several pending moves (%s); give owner/name", cut(ref, 80), strings.Join(keys, ", "))
	}
	m := hit[0]
	if m.Cloning {
		return m, fmt.Errorf("the move of %s: %w", m.Key, ErrMoveCloning)
	}
	res, err := db.Exec(`DELETE FROM home_moves WHERE key = ? AND (cloning_at = 0 OR cloning_at < ?)`, m.Key, now.Add(-CloneWindow).Unix())
	if err != nil {
		return PendingMove{}, fmt.Errorf("gitsync: cancel move of %s: %w", m.Key, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// A clone began between the check and the delete.
		return m, fmt.Errorf("the move of %s: %w", m.Key, ErrMoveCloning)
	}
	_ = events.Record(db, "home_move_cancelled", "", fmt.Sprintf("pending home move of %s from device %s cancelled by %s", m.Key, m.Device, who))
	return m, nil
}

// PendingMoveOf returns the pending move of key (any case), if one exists.
func PendingMoveOf(db *state.DB, key string, now time.Time) (PendingMove, bool, error) {
	moves, err := ListPendingMoves(db, now)
	if err != nil {
		return PendingMove{}, false, err
	}
	for _, m := range moves {
		if strings.EqualFold(m.Key, key) {
			return m, true, nil
		}
	}
	return PendingMove{}, false, nil
}

// RecordMove records (or replaces) the pending home move of key in one transaction. A move that is being
// cloned (marked cloning, within CloneWindow) is never touched, under any spelling of the key, whatever its
// age: the write is conditional on cloning_at, so a clone that starts between a caller's check and this
// call still wins. It returns ErrMoveCloning then and changes nothing.
func RecordMove(db *state.DB, key, device, localID, base string, now time.Time) error {
	cutoff := now.Add(-CloneWindow).Unix()
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("gitsync: record move of %s: %w", key, err)
	}
	defer func() { _ = tx.Rollback() }()
	// The same repo under another spelling is replaced, unless it is being cloned.
	if _, err := tx.Exec(`DELETE FROM home_moves WHERE key = ? COLLATE NOCASE AND key != ? AND (cloning_at = 0 OR cloning_at < ?)`, key, key, cutoff); err != nil {
		return fmt.Errorf("gitsync: record move of %s: %w", key, err)
	}
	var other int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM home_moves WHERE key = ? COLLATE NOCASE AND key != ?`, key, key).Scan(&other); err != nil {
		return fmt.Errorf("gitsync: record move of %s: %w", key, err)
	}
	if other > 0 {
		return fmt.Errorf("the move of %s: %w", key, ErrMoveCloning)
	}
	res, err := tx.Exec(`INSERT INTO home_moves (key, device, local_id, created, base_branch) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET device = excluded.device, local_id = excluded.local_id, created = excluded.created, base_branch = excluded.base_branch, cloning_at = 0
		WHERE home_moves.cloning_at = 0 OR home_moves.cloning_at < ?`, key, device, localID, now.Unix(), base, cutoff)
	if err != nil {
		return fmt.Errorf("gitsync: record move of %s: %w", key, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("the move of %s: %w", key, ErrMoveCloning)
	}
	return tx.Commit()
}

// deleteStaleMove removes the pending move row of key (the exact key) unless it is being cloned.
func deleteStaleMove(db *state.DB, key string, now time.Time) error {
	res, err := db.Exec(`DELETE FROM home_moves WHERE key = ? AND (cloning_at = 0 OR cloning_at < ?)`, key, now.Add(-CloneWindow).Unix())
	if err != nil {
		return fmt.Errorf("gitsync: replace the stale home move of %s: %w", key, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var left int
		if err := db.QueryRow(`SELECT COUNT(*) FROM home_moves WHERE key = ?`, key).Scan(&left); err == nil && left > 0 {
			return fmt.Errorf("the move of %s: %w", key, ErrMoveCloning)
		}
	}
	return nil
}
