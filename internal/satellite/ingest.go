package satellite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"baton/internal/alerts"
	"baton/internal/planlimits"
	"baton/internal/state"
)

// UsagePayload is one usage row (kind usage): token counts, never content.
type UsagePayload struct {
	Tool         string `json:"tool"`
	Session      string `json:"session"`
	MsgKey       string `json:"msg_key"`
	ProjectID    string `json:"project_id"`
	Model        string `json:"model"`
	TS           int64  `json:"ts"`
	Input        int64  `json:"input"`
	Output       int64  `json:"output"`
	CacheWrite5m int64  `json:"cache_write5m"`
	CacheWrite1h int64  `json:"cache_write1h"`
	CacheRead    int64  `json:"cache_read"`
}

// SessionPayload is a live agent session (kind session). It carries no
// working directory, and a last action naming a path is cut to the tool.
type SessionPayload struct {
	Tool       string  `json:"tool"`
	Session    string  `json:"session"`
	ProjectID  string  `json:"project_id"`
	Project    string  `json:"project"`
	ItemID     string  `json:"item_id"`
	Model      string  `json:"model"`
	State      string  `json:"state"`
	StateSince int64   `json:"state_since"`
	LastAction string  `json:"last_action"`
	LastSeen   int64   `json:"last_seen"`
	Origin     string  `json:"origin"`
	USD        float64 `json:"usd"`
}

// BrainEventPayload is one brain use (kind brain_event): the operation and
// the vault-relative target, never note content. ID is the Mac's row id,
// the server's dedup key (0 from an older satellite).
type BrainEventPayload struct {
	ID        int64  `json:"id,omitempty"`
	TS        int64  `json:"ts"`
	Tool      string `json:"tool"`
	Session   string `json:"session"`
	ProjectID string `json:"project_id"`
	Op        string `json:"op"`
	Target    string `json:"target"`
}

// sessionKeep is how long the server keeps a satellite session it has not
// heard of again.
const sessionKeep = 7 * 24 * time.Hour

// StoreBatchItem is the server's Server.Ingest: it stores one new batch
// item inside the batch's transaction. Usage rows and brain events go into
// the server's usage and brain_events tables (message keys prefixed with the
// device; a project the device moved to the server maps to the server's
// id, any other to none). Every other kind keeps its latest payload per
// device and key in sat_state. A malformed payload is skipped: it would
// otherwise block the device's queue for good.
func StoreBatchItem(tx *sql.Tx, work, device string, it BatchItem, now time.Time) error {
	switch it.Kind {
	case KindUsage:
		var u UsagePayload
		if json.Unmarshal(it.Payload, &u) != nil || u.Tool == "" || u.MsgKey == "" {
			return nil
		}
		pid, err := serverProjectID(tx, device, u.ProjectID)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT OR REPLACE INTO usage (tool, session, msg_key, project_id, model, ts, input, output, cache_write5m, cache_write1h, cache_read, device)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, u.Tool, u.Session, device+":"+u.MsgKey, pid, u.Model, u.TS,
			u.Input, u.Output, u.CacheWrite5m, u.CacheWrite1h, u.CacheRead, device)
		return err
	case KindPlanLimit:
		var r planlimits.Reading
		if json.Unmarshal(it.Payload, &r) != nil {
			return nil
		}
		r.Source = device // whatever the payload says: the token names the device
		if err := planlimits.Record(tx, r, now); err != nil && !errors.Is(err, planlimits.ErrImplausible) {
			return err
		}
		return nil // an implausible reading is dropped, the rest of the batch stays
	case KindBrainEvent:
		var b BrainEventPayload
		if json.Unmarshal(it.Payload, &b) != nil || b.Op == "" {
			return nil
		}
		if b.ID > 0 {
			if seen, err := claimBrainEvent(tx, device, it.Epoch, b); err != nil || seen {
				return err
			}
		}
		pid, err := serverProjectID(tx, device, b.ProjectID)
		if err != nil {
			return err
		}
		res, err := tx.Exec(`INSERT INTO brain_events (ts, tool, session, project_id, op, target, origin) VALUES (?, ?, ?, ?, ?, ?, 'session')`,
			b.TS, b.Tool, b.Session, pid, b.Op, b.Target)
		if err != nil || b.ID <= 0 {
			return err
		}
		ev, err := res.LastInsertId()
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO sat_brain_seen (device, epoch, local_id, event_id) VALUES (?, ?, ?, ?)`, device, it.Epoch, b.ID, ev)
		return err
	case KindTotals:
		return storeTotals(tx, device, it, now)
	case KindDropped:
		return storeDropped(tx, device, it, now)
	case KindSetup:
		return storeSetup(tx, device, it, now)
	case KindWithdraw:
		var w WithdrawPayload
		if json.Unmarshal(it.Payload, &w) != nil {
			return nil
		}
		if isPseudonym(work, w.Withdraw) {
			return withdrawPseudonym(tx, device, w.Withdraw)
		}
		if !localIDRe.MatchString(w.Withdraw) {
			return nil
		}
		return withdrawProject(tx, device, w.Withdraw, w.Moved)
	}
	key, ok := stateKey(it)
	if !ok {
		return nil
	}
	if _, err := tx.Exec(`INSERT INTO sat_state (device, kind, key, payload, updated) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(device, kind, key) DO UPDATE SET payload = excluded.payload, updated = excluded.updated`,
		device, it.Kind, key, string(it.Payload), now.Unix()); err != nil {
		return err
	}
	if it.Kind == KindSession {
		_, err := tx.Exec(`DELETE FROM sat_state WHERE kind = ? AND updated < ?`, KindSession, now.Add(-sessionKeep).Unix())
		return err
	}
	return nil
}

// storeDropped records that a Mac's outbox hit its cap: an alert in the health strip (it
// expires by itself, see alerts.MacDroppedPrefix) and an event. The numbers of that Mac have a
// gap for the dropped usage, sessions and brain events; nothing else of it is affected.
func storeDropped(tx *sql.Tx, device string, it BatchItem, now time.Time) error {
	var d DroppedPayload
	if json.Unmarshal(it.Payload, &d) != nil || d.Dropped <= 0 {
		return nil
	}
	msg := fmt.Sprintf("the Mac %s dropped %d queued items (usage %d, sessions %d, brain events %d) after a long outage: its usage and activity numbers have a gap",
		device, d.Dropped, d.Usage, d.Session, d.BrainEvent)
	if _, err := tx.Exec(`INSERT INTO ops_alerts (name, message, since, updated) VALUES (?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET message = excluded.message, updated = excluded.updated`,
		alerts.MacDroppedPrefix+device, msg, now.Unix(), now.Unix()); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO events (ts, kind, project_id, text) VALUES (?, 'satellite', '', ?)`, now.Unix(), msg)
	return err
}

// storeSetup keeps an alert while a Mac reports problems with its own setup (names only, see
// SetupPayload) and clears it when it reports none. The text never names a profile, term or path.
func storeSetup(tx *sql.Tx, device string, it BatchItem, now time.Time) error {
	var p SetupPayload
	if json.Unmarshal(it.Payload, &p) != nil {
		return nil
	}
	name := alerts.MacSetupPrefix + device
	var clean []string
	for _, n := range p.Problems {
		// Only the names this version knows, once each, at most maxSetupProblems: the text goes to Telegram.
		if slices.Contains(SetupNames, n) && !slices.Contains(clean, n) && len(clean) < maxSetupProblems {
			clean = append(clean, n)
		}
	}
	if len(clean) == 0 {
		_, err := tx.Exec(`DELETE FROM ops_alerts WHERE name = ?`, name)
		return err
	}
	msg := fmt.Sprintf("the Mac %s has %d setup problem(s) (%s): run baton doctor on it", device, len(clean), strings.Join(clean, ", "))
	_, err := tx.Exec(`INSERT INTO ops_alerts (name, message, since, updated) VALUES (?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET message = excluded.message, updated = excluded.updated`, name, msg, now.Unix(), now.Unix())
	return err
}

// SetupNames are the setup problems a Mac may report (cmd/baton's upgrade findings); anything else a
// device sends is dropped.
var SetupNames = []string{"upgrade-work-profile", "upgrade-roots", "upgrade-vault", "upgrade-lock-dir",
	"upgrade-owner-handle", "upgrade-name-rules", "upgrade-profile-kept", "upgrade-baton-repo"}

const maxSetupProblems = 16

// claimBrainEvent reports whether a brain event with the Mac's id (in the
// batch's epoch) is already stored: under that id, or as a row an older satellite sent
// without one (same time, tool, session, operation and target, not claimed
// by another id), which it then claims. Without the claim a backfill would
// count the events exported before ids were sent twice.
func claimBrainEvent(tx *sql.Tx, device, epoch string, b BrainEventPayload) (bool, error) {
	var ev int64
	err := tx.QueryRow(`SELECT event_id FROM sat_brain_seen WHERE device = ? AND epoch = ? AND local_id = ?`, device, epoch, b.ID).Scan(&ev)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	err = tx.QueryRow(`SELECT e.id FROM brain_events e WHERE e.ts = ? AND e.tool = ? AND e.session = ? AND e.op = ? AND e.target = ?
		AND e.origin = 'session' AND NOT EXISTS (SELECT 1 FROM sat_brain_seen s WHERE s.event_id = e.id)
		ORDER BY e.id LIMIT 1`, b.TS, b.Tool, b.Session, b.Op, b.Target).Scan(&ev)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(`INSERT INTO sat_brain_seen (device, epoch, local_id, event_id) VALUES (?, ?, ?, ?)`, device, epoch, b.ID, ev)
	return err == nil, err
}

// storeTotals keeps a project's latest day totals. Totals without item
// counts (a past day sent by a backfill) keep the counts stored for that
// day before: the backfill does not know a past day's counts.
func storeTotals(tx *sql.Tx, device string, it BatchItem, now time.Time) error {
	key, ok := stateKey(it)
	if !ok {
		return nil
	}
	payload := it.Payload
	var t TotalsPayload
	if json.Unmarshal(payload, &t) == nil && len(t.Counts) == 0 {
		var prev string
		err := tx.QueryRow(`SELECT payload FROM sat_state WHERE device = ? AND kind = ? AND key = ?`, device, KindTotals, key).Scan(&prev)
		var old TotalsPayload
		switch {
		case err == nil && json.Unmarshal([]byte(prev), &old) == nil && len(old.Counts) > 0:
			t.Counts = old.Counts
			b, err := json.Marshal(t)
			if err != nil {
				return err
			}
			payload = b
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return err
		}
	}
	_, err := tx.Exec(`INSERT INTO sat_state (device, kind, key, payload, updated) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(device, kind, key) DO UPDATE SET payload = excluded.payload, updated = excluded.updated`,
		device, KindTotals, key, string(payload), now.Unix())
	return err
}

// stateKey returns the sat_state key of an item (false for a malformed one).
func stateKey(it BatchItem) (string, bool) {
	var f struct {
		ProjectID string `json:"project_id"`
		ID        string `json:"id"`
		RunID     string `json:"run_id"`
		Day       string `json:"day"`
		Tool      string `json:"tool"`
		Session   string `json:"session"`
	}
	if json.Unmarshal(it.Payload, &f) != nil {
		return "", false
	}
	var k string
	switch it.Kind {
	case KindSession:
		if f.Tool != "" && f.Session != "" {
			k = f.Tool + "/" + f.Session
		}
	case KindProject, KindGate:
		k = f.ProjectID
	case KindItem:
		if f.ProjectID != "" && f.ID != "" {
			k = f.ProjectID + "/" + f.ID
		}
	case KindRun:
		k = f.RunID
	case KindTotals:
		if f.ProjectID != "" && f.Day != "" {
			k = f.ProjectID + "/" + f.Day
		}
	}
	return k, k != ""
}

// serverProjectID maps a satellite's local project id to the server project
// it was moved to ("" when it was not).
func serverProjectID(tx *sql.Tx, device, localID string) (string, error) {
	if localID == "" {
		return "", nil
	}
	var pid string
	err := tx.QueryRow(`SELECT project_id FROM project_keys WHERE device = ? AND local_id = ? AND project_id != '' LIMIT 1`, device, localID).Scan(&pid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return pid, err
}

// MacSession is a satellite's live session as the server shows it.
type MacSession struct {
	Device string // the paired device's name
	SessionPayload
}

// MacSessions lists the sessions satellites reported, seen at or after
// since, newest first. ProjectID is the server's id of a project the device
// moved to the server, "" for any other (Project keeps the name).
func MacSessions(db *state.DB, since time.Time) ([]MacSession, error) {
	rows, err := db.Query(`SELECT COALESCE(d.name, s.device), s.payload, COALESCE(
			(SELECT pk.project_id FROM project_keys pk WHERE pk.device = s.device AND pk.project_id != ''
				AND pk.local_id = json_extract(s.payload, '$.project_id') LIMIT 1), '')
		FROM sat_state s LEFT JOIN devices d ON d.id = s.device
		WHERE s.kind = ?`, KindSession)
	if err != nil {
		return nil, fmt.Errorf("satellite sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []MacSession
	for rows.Next() {
		var m MacSession
		var payload, serverID string
		if err := rows.Scan(&m.Device, &payload, &serverID); err != nil {
			return nil, fmt.Errorf("satellite sessions: %w", err)
		}
		if json.Unmarshal([]byte(payload), &m.SessionPayload) != nil || m.LastSeen < since.Unix() {
			continue
		}
		m.ProjectID = serverID
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("satellite sessions: %w", err)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].LastSeen > out[j].LastSeen })
	return out, nil
}

// withdrawPseudonym forgets the totals a device sent under a pseudonym (and
// any other row keyed by it): the project now sends them under its real id.
// Only this device's rows go; another device's <work>-<n> is another project.
// That includes the totals of every past day: the history kept while uploads
// were off is not kept on the server once uploads are on.
func withdrawPseudonym(tx *sql.Tx, device, pseudonym string) error {
	if _, err := tx.Exec(`DELETE FROM sat_state WHERE device = ?
		AND (json_extract(payload, '$.project_id') = ? OR key = ? OR key LIKE ?)`,
		device, pseudonym, pseudonym, pseudonym+"/%"); err != nil {
		return fmt.Errorf("withdraw %s: %w", pseudonym, err)
	}
	return nil
}

// withdrawProject forgets what a device sent about one of its projects:
// project, items, runs (with their file names), gate results, sessions and
// totals under the real id, and the project key unless the project was
// moved to the server. For a moved project (moved) only the project, items
// and gate results go: its runs, sessions and totals are its history on the
// Mac and show under the server's project. Totals under a pseudonym are
// withdrawn by withdrawPseudonym, not here.
func withdrawProject(tx *sql.Tx, device, localID string, moved bool) error {
	kinds := []any{KindProject, KindItem, KindRun, KindGate, KindSession, KindTotals}
	if moved {
		kinds = []any{KindProject, KindItem, KindGate}
	}
	q := `DELETE FROM sat_state WHERE device = ? AND kind IN (?` + strings.Repeat(", ?", len(kinds)-1) + `)
		AND json_extract(payload, '$.project_id') = ?`
	args := append(append([]any{device}, kinds...), localID)
	if _, err := tx.Exec(q, args...); err != nil {
		return fmt.Errorf("withdraw %s: %w", localID, err)
	}
	if _, err := tx.Exec(`DELETE FROM project_keys WHERE key = ? AND device = ? AND project_id = ''`, device+"/"+localID, device); err != nil {
		return fmt.Errorf("withdraw %s: %w", localID, err)
	}
	return nil
}
