package satellite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"baton/internal/config"
	"baton/internal/restrict"
	"baton/internal/settings"
	"baton/internal/state"
)

// KeyWorkProfileApplied is the settings key that records which work profile name the stored data
// (projects, pseudonyms, satellite state) was written under.
const KeyWorkProfileApplied = "work_profile_applied"

// UpgradeRequiredError: the database was written before work_profile_name existed (or under a name the
// config no longer gives) and the config file does not set the key. Baton refuses to start rather than
// guess which projects are work: guessing wrong would show them to Telegram or an agent.
type UpgradeRequiredError struct {
	// Stored is the work profile the data carries ("" = not known, the data is there but names none).
	Stored string
}

func (e *UpgradeRequiredError) Error() string {
	if e.Stored == "" {
		return "work_profile_name is not set in the config file, and this database predates it"
	}
	return fmt.Sprintf("work_profile_name is not set in the config file, and this database holds the work profile %q", e.Stored)
}

// CheckWorkProfile is the precondition of ApplyWorkProfile, without writing: with work_profile_name set
// in the file it is always fine; without it the database must be new, or have been started with the
// built-in default name ("work") before. A marker naming any other profile is sticky: a later config
// that drops the key is refused as well.
func CheckWorkProfile(db *state.DB, explicit bool) error {
	if explicit {
		return nil
	}
	if marker := settings.Get(db, KeyWorkProfileApplied, ""); marker != "" {
		if strings.EqualFold(marker, config.DefaultWorkProfile) {
			return nil
		}
		return &UpgradeRequiredError{Stored: marker}
	}
	if !hasAnyData(db) {
		return nil
	}
	err := &UpgradeRequiredError{}
	if stored, _ := StoredWorkProfiles(db); len(stored) > 0 {
		err.Stored = stored[0]
	}
	return err
}

// ApplyWorkProfile makes the stored data match the configured work profile name to. explicit says
// work_profile_name is set in the config file. Without it, a database that predates the marker or whose
// marker names another profile is refused (UpgradeRequiredError, nothing is written); a new database
// gets the marker with the default name. With it, the name the data was written under (the marker, else
// the work profile the data itself carries) is compared with to: the same name only writes the marker,
// another renames the profile of every project and the <name>-<n> pseudonyms (project keys, satellite
// state, queued payloads, the withdrawn record) in one transaction. When both the old and the new
// satellite-state row exist, the newer one is kept. A pseudonym collision elsewhere aborts and changes
// nothing.
func ApplyWorkProfile(db *state.DB, to string, explicit bool) (renamed bool, err error) {
	if err := CheckWorkProfile(db, explicit); err != nil {
		return false, err
	}
	to = strings.TrimSpace(to)
	if to == "" {
		return false, errNoWorkProfile
	}
	marker := settings.Get(db, KeyWorkProfileApplied, "")
	if !explicit {
		if marker == "" {
			return false, settings.Set(db, KeyWorkProfileApplied, to) // a new database
		}
		return false, nil
	}
	from := marker
	if from == "" {
		if stored, _ := StoredWorkProfiles(db); len(stored) > 0 {
			from = stored[0]
		}
	}
	if from == "" || strings.EqualFold(from, to) {
		if marker != to {
			return false, settings.Set(db, KeyWorkProfileApplied, to)
		}
		return false, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return false, fmt.Errorf("work profile: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, step := range []func(*sql.Tx, string, string) error{renameProfiles, renameProjectKeys, renameSatState, renameQueued, renameWithdrawn} {
		if err := step(tx, from, to); err != nil {
			return false, fmt.Errorf("work profile %s -> %s: %w", from, to, err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, KeyWorkProfileApplied, to); err != nil {
		return false, fmt.Errorf("work profile: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("work profile: %w", err)
	}
	return true, nil
}

// historyTables are the tables whose rows mean "this database has run before" (a build with the
// built-in work profile wrote them): the projects themselves, what the Macs sent, runs, usage, devices
// and the satellite queues.
var historyTables = []string{"projects", "project_keys", "sat_state", "runs", "usage", "devices", "sat_outbox", "sat_commands"}

// hasAnyData reports whether the database holds anything a work profile name could apply to.
func hasAnyData(db *state.DB) bool {
	for _, t := range historyTables {
		var n int
		if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM ` + t + `)`).Scan(&n); err != nil || n > 0 {
			return true // unreadable: take the careful path
		}
	}
	return false
}

// repseudo rewrites s when it is a pseudonym of from (or a key built on one: "<pseudonym>/...",
// "<device>/<pseudonym>"); ok says whether it changed.
func repseudo(s, from, to string) (string, bool) {
	if pre, rest, found := strings.Cut(s, "/"); found {
		if isPseudonym(from, pre) {
			return to + pre[len(from):] + "/" + rest, true
		}
		if isPseudonym(from, rest) {
			return pre + "/" + to + rest[len(from):], true
		}
		return s, false
	}
	if isPseudonym(from, s) {
		return to + s[len(from):], true
	}
	return s, false
}

func renameProfiles(tx *sql.Tx, from, to string) error {
	_, err := tx.Exec(`UPDATE projects SET profile = ? WHERE profile = ? COLLATE NOCASE`, to, from)
	return err
}

func renameProjectKeys(tx *sql.Tx, from, to string) error {
	rows, err := tx.Query(`SELECT key, local_id FROM project_keys WHERE key LIKE ? ESCAPE '\' OR local_id LIKE ? ESCAPE '\'`, likePrefix(from), likePrefix(from))
	if err != nil {
		return err
	}
	type kl struct{ key, local string }
	var all []kl
	for rows.Next() {
		var k kl
		if err := rows.Scan(&k.key, &k.local); err != nil {
			_ = rows.Close()
			return err
		}
		all = append(all, k)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, k := range all {
		nk, ck := repseudo(k.key, from, to)
		nl, cl := repseudo(k.local, from, to)
		if !ck && !cl {
			continue
		}
		if _, err := tx.Exec(`UPDATE project_keys SET key = ?, local_id = ? WHERE key = ?`, nk, nl, k.key); err != nil {
			return fmt.Errorf("project key %s: %w", nk, err)
		}
	}
	return nil
}

// likePrefix is a LIKE pattern for text that starts with "<from>-" (with LIKE's wildcards escaped).
func likePrefix(from string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(from) + `-%`
}

// rewriteJSON renames the pseudonyms and the profile in the top-level string fields of a JSON object;
// anything that is not a JSON object is returned as it was.
func rewriteJSON(payload, from, to string) (string, bool) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &m); err != nil || m == nil {
		return payload, false
	}
	changed := false
	for k, raw := range m {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			continue
		}
		ns, ok := repseudo(s, from, to)
		if !ok && k == "profile" && strings.EqualFold(s, from) {
			ns, ok = to, true
		}
		if !ok {
			continue
		}
		b, err := json.Marshal(ns)
		if err != nil {
			continue
		}
		m[k], changed = b, true
	}
	if !changed {
		return payload, false
	}
	out, err := json.Marshal(m)
	if err != nil {
		return payload, false
	}
	return string(out), true
}

func renameSatState(tx *sql.Tx, from, to string) error {
	rows, err := tx.Query(`SELECT device, kind, key, payload, updated FROM sat_state`)
	if err != nil {
		return err
	}
	type row struct {
		device, kind, key, payload string
		updated                    int64
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.device, &r.kind, &r.key, &r.payload, &r.updated); err != nil {
			_ = rows.Close()
			return err
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, r := range all {
		nk, ck := repseudo(r.key, from, to)
		np, cp := rewriteJSON(r.payload, from, to)
		if !ck && !cp {
			continue
		}
		// The new name may already have a row (a satellite that already reports under it): keep the newer.
		var other int64
		switch err := tx.QueryRow(`SELECT updated FROM sat_state WHERE device = ? AND kind = ? AND key = ?`, r.device, r.kind, nk).Scan(&other); {
		case err == nil && nk != r.key:
			if other >= r.updated {
				if _, err := tx.Exec(`DELETE FROM sat_state WHERE device = ? AND kind = ? AND key = ?`, r.device, r.kind, r.key); err != nil {
					return fmt.Errorf("satellite state %s: %w", nk, err)
				}
				continue
			}
			if _, err := tx.Exec(`DELETE FROM sat_state WHERE device = ? AND kind = ? AND key = ?`, r.device, r.kind, nk); err != nil {
				return fmt.Errorf("satellite state %s: %w", nk, err)
			}
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if _, err := tx.Exec(`UPDATE sat_state SET key = ?, payload = ? WHERE device = ? AND kind = ? AND key = ?`, nk, np, r.device, r.kind, r.key); err != nil {
			return fmt.Errorf("satellite state %s: %w", nk, err)
		}
	}
	return nil
}

// renameQueued rewrites what is still queued (a Mac's outbox, the commands for a satellite).
func renameQueued(tx *sql.Tx, from, to string) error {
	for _, t := range []struct{ table, id, extra string }{{"sat_outbox", "seq", ""}, {"sat_commands", "id", "project_key"}} {
		cols := t.id + ", payload"
		if t.extra != "" {
			cols += ", " + t.extra
		}
		rows, err := tx.Query(`SELECT ` + cols + ` FROM ` + t.table)
		if err != nil {
			return err
		}
		type row struct {
			id      any
			payload string
			pk      sql.NullString
		}
		var all []row
		for rows.Next() {
			var r row
			dest := []any{&r.id, &r.payload}
			if t.extra != "" {
				dest = append(dest, &r.pk)
			}
			if err := rows.Scan(dest...); err != nil {
				_ = rows.Close()
				return err
			}
			all = append(all, r)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		for _, r := range all {
			np, cp := rewriteJSON(r.payload, from, to)
			if t.extra == "" {
				if cp {
					if _, err := tx.Exec(`UPDATE `+t.table+` SET payload = ? WHERE `+t.id+` = ?`, np, r.id); err != nil {
						return err
					}
				}
				continue
			}
			nk, ck := repseudo(r.pk.String, from, to)
			if cp || ck {
				if _, err := tx.Exec(`UPDATE `+t.table+` SET payload = ?, project_key = ? WHERE `+t.id+` = ?`, np, nk, r.id); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func renameWithdrawn(tx *sql.Tx, from, to string) error {
	var raw string
	err := tx.QueryRow(`SELECT value FROM settings WHERE key = ?`, keyWithdrawnPseudonyms).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var list []string
	if json.Unmarshal([]byte(raw), &list) != nil {
		return nil // a broken record is started over by the exporter
	}
	for i, s := range list {
		if ns, ok := repseudo(s, from, to); ok {
			list[i] = ns
		}
	}
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE settings SET value = ? WHERE key = ?`, string(b), keyWithdrawnPseudonyms)
	return err
}

// StoredWorkProfiles lists the distinct work profile names the stored data carries, most used first:
// the profile of a project other than "private" and the empty one, and (on a server) the profile the
// satellites reported for theirs. It is what an installation that never set work_profile_name still has
// under its old name.
func StoredWorkProfiles(db *state.DB) ([]string, error) {
	rows, err := db.Query(`SELECT profile, SUM(n) AS n FROM (
			SELECT profile, COUNT(*) AS n FROM projects GROUP BY profile
			UNION ALL
			SELECT json_extract(payload, '$.profile') AS profile, COUNT(*) AS n FROM sat_state
				WHERE kind = ? AND json_valid(payload) GROUP BY 1)
		WHERE profile IS NOT NULL AND profile <> '' AND profile <> ? COLLATE NOCASE
		GROUP BY profile COLLATE NOCASE ORDER BY n DESC, profile`, KindProject, restrict.PrivateProfile)
	if err != nil {
		return nil, fmt.Errorf("stored work profiles: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var p string
		var n int
		if err := rows.Scan(&p, &n); err != nil {
			return nil, fmt.Errorf("stored work profiles: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
