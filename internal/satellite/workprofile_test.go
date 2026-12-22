package satellite

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/settings"
	"baton/internal/state"
)

func profileDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	exec := func(q string, a ...any) {
		if _, err := db.Exec(q, a...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO projects (id, name, path, profile) VALUES ('p1','shop','/x/shop','yonder'), ('p2','mine','/x/mine','private')`)
	exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES
		('yonder-1', 'pseudonym', 'p1', 'p1'),
		('mac/yonder-1', 'mac', 'yonder-1', ''),
		('mac/real', 'mac', 'real', '')`)
	exec(`INSERT INTO sat_state (device, kind, key, payload, updated) VALUES
		('mac', 'project', 'yonder-1', '{"project_id":"yonder-1","name":"yonder-1","profile":"yonder","upload":false}', 1),
		('mac', 'totals', 'yonder-1/2026-12-20', '{"project_id":"yonder-1","usd":1.5,"runs":2}', 1),
		('mac', 'project', 'real', '{"project_id":"real","name":"real","profile":"private"}', 1)`)
	if err := settings.Set(db, "sat_withdrawn_pseudonyms", `["yonder-1","yonder-2"]`); err != nil {
		t.Fatal(err)
	}
	return db
}

func count(t *testing.T, db *state.DB, q string, a ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, a...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The owner's work profile stays "yonder": nothing stored changes, only the marker is written.
func TestApplyWorkProfileSameNameIsANoOp(t *testing.T) {
	db := profileDB(t)
	if renamed, err := ApplyWorkProfile(db, "yonder", true); err != nil || renamed {
		t.Fatalf("renamed %v, err %v", renamed, err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM projects WHERE profile = 'yonder'`); n != 1 {
		t.Fatalf("profile rows = %d", n)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM project_keys WHERE key LIKE '%yonder-1'`); n != 2 {
		t.Fatalf("keys = %d", n)
	}
	if got := settings.Get(db, KeyWorkProfileApplied, ""); got != "yonder" {
		t.Fatalf("marker = %q", got)
	}
	// Again: still nothing.
	if renamed, err := ApplyWorkProfile(db, "yonder", true); err != nil || renamed {
		t.Fatalf("second run: renamed %v, err %v", renamed, err)
	}
}

// A different configured name rewrites the stored profile and the pseudonyms once, and only then.
func TestApplyWorkProfileRenames(t *testing.T) {
	db := profileDB(t)
	renamed, err := ApplyWorkProfile(db, "acme", true)
	if err != nil || !renamed {
		t.Fatalf("renamed %v, err %v", renamed, err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM projects WHERE profile = 'acme' AND id = 'p1'`); n != 1 {
		t.Fatal("project profile not rewritten")
	}
	if n := count(t, db, `SELECT COUNT(*) FROM projects WHERE profile = 'private'`); n != 1 {
		t.Fatal("a private project was touched")
	}
	if n := count(t, db, `SELECT COUNT(*) FROM project_keys WHERE key = 'acme-1' AND device = 'pseudonym' AND local_id = 'p1'`); n != 1 {
		t.Fatal("Mac pseudonym key not rewritten")
	}
	if n := count(t, db, `SELECT COUNT(*) FROM project_keys WHERE key = 'mac/acme-1' AND local_id = 'acme-1'`); n != 1 {
		t.Fatal("server key of the pseudonym not rewritten")
	}
	if n := count(t, db, `SELECT COUNT(*) FROM project_keys WHERE key = 'mac/real'`); n != 1 {
		t.Fatal("a real key was touched")
	}
	if n := count(t, db, `SELECT COUNT(*) FROM sat_state WHERE key = 'acme-1' AND json_extract(payload,'$.project_id') = 'acme-1' AND json_extract(payload,'$.profile') = 'acme' AND json_extract(payload,'$.name') = 'acme-1'`); n != 1 {
		t.Fatal("project row not rewritten")
	}
	if n := count(t, db, `SELECT COUNT(*) FROM sat_state WHERE key = 'acme-1/2026-12-20' AND json_extract(payload,'$.project_id') = 'acme-1' AND json_extract(payload,'$.usd') = 1.5`); n != 1 {
		t.Fatal("totals row not rewritten")
	}
	if n := count(t, db, `SELECT COUNT(*) FROM sat_state WHERE key = 'real'`); n != 1 {
		t.Fatal("a real row was touched")
	}
	if got := settings.Get(db, "sat_withdrawn_pseudonyms", ""); got != `["acme-1","acme-2"]` {
		t.Fatalf("withdrawn = %q", got)
	}
	if got := settings.Get(db, KeyWorkProfileApplied, ""); got != "acme" {
		t.Fatalf("marker = %q", got)
	}
	// Idempotent.
	if renamed, err := ApplyWorkProfile(db, "acme", true); err != nil || renamed {
		t.Fatalf("second run: renamed %v, err %v", renamed, err)
	}
}

// A pseudonym the new name already owns is a conflict: nothing is changed and the marker stays.
func TestApplyWorkProfileConflictChangesNothing(t *testing.T) {
	db := profileDB(t)
	if _, err := db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES ('acme-1', 'pseudonym', 'p9', 'p9')`); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyWorkProfile(db, "acme", true); err == nil {
		t.Fatal("want an error")
	}
	if n := count(t, db, `SELECT COUNT(*) FROM projects WHERE profile = 'yonder'`); n != 1 {
		t.Fatal("projects were rewritten despite the error")
	}
	if got := settings.Get(db, KeyWorkProfileApplied, ""); got != "" {
		t.Fatalf("marker = %q", got)
	}
}

// With the marker naming another profile than the legacy default, that one is the stored name.
func TestApplyWorkProfileUsesTheMarker(t *testing.T) {
	db := profileDB(t)
	if _, err := db.Exec(`UPDATE projects SET profile = 'acme' WHERE id = 'p1'`); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(db, KeyWorkProfileApplied, "acme"); err != nil {
		t.Fatal(err)
	}
	if renamed, err := ApplyWorkProfile(db, "globex", true); err != nil || !renamed {
		t.Fatalf("renamed %v, err %v", renamed, err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM projects WHERE profile = 'globex'`); n != 1 {
		t.Fatal("not renamed")
	}
}

// A new database has nothing written under another name: only the marker is set.
func TestApplyWorkProfileOnANewDatabase(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if renamed, err := ApplyWorkProfile(db, "acme", true); err != nil || renamed {
		t.Fatalf("renamed %v, err %v", renamed, err)
	}
	if got := settings.Get(db, KeyWorkProfileApplied, ""); got != "acme" {
		t.Fatalf("marker = %q", got)
	}
	// Later, data written under acme follows a rename like any other.
	if _, err := db.Exec(`INSERT INTO projects (id, name, path, profile) VALUES ('p', 'x', '/x', 'acme')`); err != nil {
		t.Fatal(err)
	}
	if renamed, err := ApplyWorkProfile(db, "globex", true); err != nil || !renamed {
		t.Fatalf("renamed %v, err %v", renamed, err)
	}
}

// A config that does not set work_profile_name, on a database that predates it (data, no marker) or whose
// marker names another profile: refused, nothing is written, nothing is renamed. The marker is sticky.
func TestApplyWorkProfileUnsetKeyRefusesAnOldDatabase(t *testing.T) {
	db := profileDB(t)
	for _, to := range []string{"work", "acme"} {
		_, err := ApplyWorkProfile(db, to, false)
		var up *UpgradeRequiredError
		if !errors.As(err, &up) || up.Stored != "yonder" {
			t.Fatalf("%s: err = %v", to, err)
		}
	}
	if n := count(t, db, `SELECT COUNT(*) FROM projects WHERE profile = 'yonder'`); n != 1 {
		t.Fatalf("profile rows = %d", n)
	}
	if got := settings.Get(db, KeyWorkProfileApplied, "unset"); got != "unset" {
		t.Fatalf("the marker changed: %q", got)
	}
	// Once the marker is written (the key was set once) a config that drops the key is refused too.
	if _, err := ApplyWorkProfile(db, "yonder", true); err != nil {
		t.Fatal(err)
	}
	var up *UpgradeRequiredError
	if _, err := ApplyWorkProfile(db, "work", false); !errors.As(err, &up) || up.Stored != "yonder" {
		t.Fatalf("sticky marker: %v", err)
	}
	// With the key set again it starts.
	if _, err := ApplyWorkProfile(db, "yonder", true); err != nil {
		t.Fatal(err)
	}
}

// A new database starts without the key and gets the default name as its marker; the default name is
// never refused afterwards, whatever is stored.
func TestApplyWorkProfileUnsetKeyOnANewDatabase(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if renamed, err := ApplyWorkProfile(db, "work", false); err != nil || renamed {
		t.Fatalf("renamed %v, err %v", renamed, err)
	}
	if got := settings.Get(db, KeyWorkProfileApplied, ""); got != "work" {
		t.Fatalf("marker = %q", got)
	}
	if _, err := db.Exec(`INSERT INTO projects (id, name, path, profile) VALUES ('p', 'x', '/x', 'work'), ('q', 'y', '/y', 'private')`); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyWorkProfile(db, "work", false); err != nil {
		t.Fatalf("second start: %v", err)
	}
	// And on a server: the Mac's work project is only in the satellite state.
	if err := CheckWorkProfile(db, false); err != nil {
		t.Fatal(err)
	}
}

// When the satellite already reports under the new name, the newer row is kept instead of refusing.
func TestApplyWorkProfileKeepsTheNewerSatStateRow(t *testing.T) {
	db := profileDB(t)
	exec := func(q string, a ...any) {
		t.Helper()
		if _, err := db.Exec(q, a...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO sat_state (device, kind, key, payload, updated) VALUES ('mac', 'project', 'acme-1', '{"project_id":"acme-1","profile":"acme","note":"newer"}', 9)`)
	exec(`INSERT INTO sat_state (device, kind, key, payload, updated) VALUES ('mac', 'project', 'yonder-2', '{"project_id":"yonder-2","profile":"yonder","note":"older"}', 1)`)
	exec(`INSERT INTO sat_state (device, kind, key, payload, updated) VALUES ('mac', 'project', 'acme-2', '{"project_id":"acme-2","profile":"acme","note":"older"}', 1)`)
	exec(`UPDATE sat_state SET updated = 5 WHERE key = 'yonder-1'`)
	if _, err := ApplyWorkProfile(db, "acme", true); err != nil {
		t.Fatalf("conflict refused: %v", err)
	}
	var payload string
	if err := db.QueryRow(`SELECT payload FROM sat_state WHERE key = 'acme-1'`).Scan(&payload); err != nil || !strings.Contains(payload, "newer") {
		t.Fatalf("acme-1 = %s, %v (the row with updated=9 must win over the renamed yonder-1 with 5)", payload, err)
	}
	if err := db.QueryRow(`SELECT payload FROM sat_state WHERE key = 'acme-2'`).Scan(&payload); err != nil || !strings.Contains(payload, "older") || !strings.Contains(payload, `"project_id":"acme-2"`) {
		t.Fatalf("acme-2 = %s, %v", payload, err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM sat_state WHERE key LIKE 'yonder-%'`); n != 0 {
		t.Fatalf("%d rows still under the old name", n)
	}
}

func TestStoredWorkProfiles(t *testing.T) {
	db := profileDB(t)
	got, err := StoredWorkProfiles(db)
	if err != nil || len(got) != 1 || got[0] != "yonder" {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := db.Exec(`UPDATE projects SET profile = 'private'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM sat_state`); err != nil {
		t.Fatal(err)
	}
	if got, err := StoredWorkProfiles(db); err != nil || len(got) != 0 {
		t.Fatalf("private only: %v, %v", got, err)
	}
}

// On a server the Mac's work projects are only in the satellite state: their reported profile counts.
func TestStoredWorkProfilesSeesTheSatelliteState(t *testing.T) {
	db := profileDB(t)
	if _, err := db.Exec(`DELETE FROM projects`); err != nil {
		t.Fatal(err)
	}
	got, err := StoredWorkProfiles(db)
	if err != nil || len(got) != 1 || got[0] != "yonder" {
		t.Fatalf("got %v, %v", got, err)
	}
}

// Any recorded history counts as "an old database": an installation whose only rows are runs, usage,
// devices or the satellite queues was still written by a build with the built-in work profile.
func TestUnsetKeyRefusesWhateverTheOldDatabaseHolds(t *testing.T) {
	for _, table := range []string{"runs", "usage", "devices", "sat_outbox", "sat_commands"} {
		t.Run(table, func(t *testing.T) {
			db := newDB(t)
			rows, err := db.Query(`SELECT name, type, "notnull", dflt_value FROM pragma_table_info(?)`, table)
			if err != nil {
				t.Fatal(err)
			}
			var cols, vals []string
			for rows.Next() {
				var name, typ string
				var notnull int
				var dflt sql.NullString
				if err := rows.Scan(&name, &typ, &notnull, &dflt); err != nil {
					t.Fatal(err)
				}
				cols = append(cols, name)
				if strings.Contains(strings.ToUpper(typ), "INT") || strings.Contains(strings.ToUpper(typ), "REAL") {
					vals = append(vals, "0")
				} else {
					vals = append(vals, "''")
				}
			}
			_ = rows.Close()
			if len(cols) == 0 {
				t.Fatalf("no table %s", table)
			}
			if _, err := db.Exec(`INSERT INTO ` + table + ` (` + strings.Join(cols, ",") + `) VALUES (` + strings.Join(vals, ",") + `)`); err != nil {
				t.Fatal(err)
			}
			var up *UpgradeRequiredError
			if _, err := ApplyWorkProfile(db, "work", false); !errors.As(err, &up) {
				t.Fatalf("err = %v, want the upgrade refusal", err)
			}
		})
	}
}
