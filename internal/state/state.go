// Package state owns baton's local SQLite database.
package state

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite" // pure-Go SQLite driver
)

//go:embed migrations/*.sql
var migrations embed.FS

// KeyFreshInstall is the settings row Open writes into a database it has just created (no
// migration had ever run in it). The first `baton serve` reads and removes it: it is how a brand-new
// install is told from an existing one, whose database never gets the row. Value "1".
const KeyFreshInstall = "fresh_install"

// DB is the baton state database.
type DB struct{ *sql.DB }

// Open opens (creating if needed) the database at path and applies migrations.
func Open(path string) (*DB, error) {
	return open(path, true)
}

// OpenNoMigrate opens the database like Open but applies no migration: for the commands a deploy runs
// with the new binary while the old one still serves (baton drain), which must not change the schema
// before deploy.sh has taken its pre-deploy copy. It reads and writes only tables every release has.
// It never creates the database: a missing file (a first deploy, a restore) is an error, because an
// empty one would lack the tables those commands need.
func OpenNoMigrate(path string) (*DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("state database %s: %w", path, err)
	}
	return open(path, false)
}

func open(path string, migrate bool) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	// The path is percent-escaped: a "#" or "?" in it would end the
	// filename of the URI (a test name with "#" opened a shared file).
	dsn := "file:" + uriPath(path) + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open state: %w", err)
	}
	db.SetMaxOpenConns(1)
	if !migrate {
		return &DB{db}, nil
	}
	sub, err := fs.Sub(migrations, "migrations")
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrations fs: %w", err)
	}
	var started int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'goose_db_version'`).Scan(&started); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migration check: %w", err)
	}
	if err := repairVisibility11(db, sub); err != nil {
		_ = db.Close()
		return nil, err
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, db, sub)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrations: %w", err)
	}
	if _, err := p.Up(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if started == 0 {
		if _, err := db.Exec(`INSERT OR IGNORE INTO settings (key, value) VALUES (?, '1')`, KeyFreshInstall); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("mark new install: %w", err)
		}
	}
	return &DB{db}, nil
}

// uriPath escapes the characters that end or change the path part of a
// SQLite file: URI ('?' starts the query, '#' the fragment, '%' an escape),
// so a directory named with them cannot send two databases to one file.
func uriPath(p string) string {
	return strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(p)
}

// repairVisibility11 fixes a development database that ran the visibility
// migration while it was still numbered 00011 (branch s3/visibility before
// it took 00012, because main's 00011 is sat_brain_seen). Such a database
// has version 11 applied with the visibility schema (plan_limits) and no
// sat_brain_seen, so goose would skip main's 00011 and then fail on 00012
// (duplicate table and columns). The repair runs main's 00011 and records
// 00012 as applied, in one transaction. It matches only that exact state
// and changes nothing else.
func repairVisibility11(db *sql.DB, sub fs.FS) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'goose_db_version'`).Scan(&n); err != nil || n == 0 {
		return err
	}
	var v11, v12, plan, seen int
	err := db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM goose_db_version WHERE version_id = 11 AND is_applied),
		(SELECT COUNT(*) FROM goose_db_version WHERE version_id = 12),
		(SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'plan_limits'),
		(SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'sat_brain_seen')`).Scan(&v11, &v12, &plan, &seen)
	if err != nil {
		return fmt.Errorf("migration check: %w", err)
	}
	if v11 == 0 || v12 > 0 || plan == 0 || seen > 0 {
		return nil
	}
	body, err := fs.ReadFile(sub, "00011_sat_brain_seen.sql")
	if err != nil {
		return fmt.Errorf("repair migration 00011: %w", err)
	}
	up, _, ok := strings.Cut(string(body), "-- +goose Down")
	if !ok {
		return errors.New("repair migration 00011: no Down section")
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("repair migration 00011: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(up); err != nil {
		return fmt.Errorf("repair migration 00011: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO goose_db_version (version_id, is_applied) VALUES (12, 1)`); err != nil {
		return fmt.Errorf("repair migration 00011: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("repair migration 00011: %w", err)
	}
	slog.Warn("state: repaired a database that ran the visibility migration as 00011: applied 00011_sat_brain_seen, recorded 00012 as applied")
	return nil
}
