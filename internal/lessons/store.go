package lessons

import (
	"encoding/json"
	"fmt"
	"time"

	"baton/internal/dispatch"
	"baton/internal/state"
)

// Outcomes of reading a run (run_lessons.outcome).
const (
	OutcomeProposed = "proposed"
	OutcomeNothing  = "nothing"
	OutcomeFailed   = "failed"
	// A run with one of these is still unread. A claim found by a later tick was interrupted.
	outcomeClaimed = "claimed"
	outcomeWaiting = "waiting"
)

type record struct {
	runID, readerRun, outcome, detail, skill, lessonsRef, skillRef string
	lessons                                                        []string
	at, retryAfter                                                 time.Time
	refund                                                         int // 1: this try does not count
}

// claim marks the run as being read, before anything is paid for, and returns which try this is.
func claim(db *state.DB, runID string, at time.Time) (tries int, err error) {
	err = db.QueryRow(`INSERT INTO run_lessons (run_id, at, outcome, tries) VALUES (?, ?, ?, 1)
		ON CONFLICT(run_id) DO UPDATE SET outcome = excluded.outcome, tries = tries + 1, retry_after = 0 RETURNING tries`,
		runID, at.Unix(), outcomeClaimed).Scan(&tries)
	if err != nil {
		return 0, fmt.Errorf("run lessons: %w", err)
	}
	return tries, nil
}

// retryAt is when a released run may be read again (the zero time: now).
func retryAt(db *state.DB, runID string) time.Time {
	var at int64
	if db.QueryRow(`SELECT retry_after FROM run_lessons WHERE run_id = ?`, runID).Scan(&at) != nil || at == 0 {
		return time.Time{}
	}
	return time.Unix(at, 0)
}

func finish(db *state.DB, runID, outcome string) error {
	if _, err := db.Exec(`UPDATE run_lessons SET outcome = ? WHERE run_id = ?`, outcome, runID); err != nil {
		return fmt.Errorf("run lessons: %w", err)
	}
	return nil
}

// save writes what came of a claimed run.
func save(db *state.DB, r record) error {
	if r.lessons == nil {
		r.lessons = []string{}
	}
	b, err := json.Marshal(r.lessons)
	if err != nil {
		return err
	}
	var after int64
	if !r.retryAfter.IsZero() {
		after = r.retryAfter.Unix()
	}
	_, err = db.Exec(`UPDATE run_lessons SET at = ?, reader_run = ?, outcome = ?, detail = ?, lessons = ?, skill = ?, lessons_ref = ?,
		skill_ref = ?, retry_after = ?, tries = tries - ? WHERE run_id = ?`,
		r.at.Unix(), r.readerRun, r.outcome, r.detail, string(b), r.skill, r.lessonsRef, r.skillRef, after, r.refund, r.runID)
	if err != nil {
		return fmt.Errorf("run lessons: %w", err)
	}
	return nil
}

// earlier returns the lessons and skill names already proposed, newest first, whatever the owner
// answered: a rejected one is not proposed again either.
func earlier(db *state.DB, n int) (lessons, skills []string, err error) {
	rows, err := db.Query(`SELECT lessons, skill FROM run_lessons WHERE outcome = ? ORDER BY at DESC, rowid DESC LIMIT ?`, OutcomeProposed, n)
	if err != nil {
		return nil, nil, fmt.Errorf("run lessons: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var text, skill string
		if err := rows.Scan(&text, &skill); err != nil {
			return nil, nil, err
		}
		var ls []string
		if json.Unmarshal([]byte(text), &ls) == nil {
			lessons = append(lessons, ls...)
		}
		if skill != "" {
			skills = append(skills, skill)
		}
	}
	return lessons, skills, rows.Err()
}

// unread returns the runs to read, oldest first: task runs that ended since then with a result of
// their own, each the last run of its item (an earlier attempt is part of the last one's history).
func unread(db *state.DB, since time.Time) ([]string, error) {
	return ids(db, `SELECT r.id FROM runs r WHERE r.state IN (?, ?, ?, ?) AND r.ended >= ? AND r.cause = ''
		AND r.item_id NOT LIKE '`+dispatch.RoutineItemPrefix+`%'
		AND NOT EXISTS (SELECT 1 FROM run_lessons l WHERE l.run_id = r.id AND l.outcome NOT IN (?, ?))
		AND NOT EXISTS (SELECT 1 FROM runs n WHERE n.project_id = r.project_id AND n.item_id = r.item_id
			AND (n.started > r.started OR (n.started = r.started AND n.rowid > r.rowid)))
		ORDER BY r.ended, r.rowid`,
		dispatch.StateReview, dispatch.StateMerged, dispatch.StateFailed, dispatch.StateDiscarded, since.Unix(),
		outcomeClaimed, outcomeWaiting)
}

// attempts returns the ids of the item's runs before run r, newest first.
func attempts(db *state.DB, r dispatch.Run, n int) ([]string, error) {
	return ids(db, `SELECT id FROM runs WHERE project_id = ? AND item_id = ? AND id != ? ORDER BY started DESC, rowid DESC LIMIT ?`,
		r.ProjectID, r.ItemID, r.ID, n)
}

// ids reads one text column to its end: the state database has one connection, so nothing else may
// be asked while the rows are open.
func ids(db *state.DB, query string, args ...any) ([]string, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("run lessons: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func startSHA(db *state.DB, runID string) string {
	out, err := ids(db, `SELECT start_sha FROM runs WHERE id = ?`, runID)
	if err != nil || len(out) == 0 {
		return ""
	}
	return out[0]
}
