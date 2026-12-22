package usage

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"baton/internal/config"
	"baton/internal/planlimits"
	"baton/internal/state"
)

// Sources are the log folders to ingest. An empty or missing folder is skipped.
type Sources struct {
	ClaudeDir, CodexDir string
	// RunLogs is the server role's <agent home>/logs: the runner moves each
	// run's session logs to <run>/claude and <run>/codex there. The agent
	// user writes them, so only runs Baton knows count (a Claude run with
	// its own session only), and every message key is scoped to the run, so
	// an agent's line can never replace a row of another source.
	RunLogs string
}

// runScope is the run whose logs are being read (RunLogs).
type runScope struct{ id, tool, session string }

// DefaultSources are ~/.claude/projects and ~/.codex/sessions.
func DefaultSources() Sources {
	h := config.Home()
	return Sources{
		ClaudeDir: filepath.Join(h, ".claude", "projects"),
		CodexDir:  filepath.Join(h, ".codex", "sessions"),
	}
}

// SessionInfo describes a session whose last activity advanced in this ingest.
type SessionInfo struct {
	Tool, Session, ProjectID, Model string
	Last                            time.Time
}

// Stats summarises one Ingest run.
type Stats struct {
	Files       int // files (re)read
	Records     int // usage rows upserted
	NewSessions []SessionInfo
}

type fileState struct{ offset, size, mtime int64 }

type ingester struct {
	db       *state.DB
	resolve  func(string) string
	projects map[string]string
	files    map[string]fileState
	stats    Stats
	advanced map[[2]string]int // index into stats.NewSessions
	// scope is set while a run's logs (Sources.RunLogs) are read.
	scope *runScope
}

// Ingest reads new usage from src into db. resolve maps a cwd to a project ID
// ("" = unassigned). Claude files resume at the stored byte offset (complete
// lines only); Codex files are re-parsed when their size or mtime changed.
// Rows are keyed by (tool, msg_key), so re-ingesting never double counts.
// Per-file errors do not stop the run; they are joined into the returned error
// and Stats still reflects everything that was ingested.
func Ingest(ctx context.Context, db *state.DB, src Sources, resolve func(cwd string) string) (Stats, error) {
	if resolve == nil {
		resolve = func(string) string { return "" }
	}
	in := &ingester{
		db: db, resolve: resolve,
		projects: map[string]string{},
		advanced: map[[2]string]int{},
	}
	if err := in.loadFiles(ctx); err != nil {
		return Stats{}, err
	}
	var errs []error
	walk := func(root string, match func(string) bool, do func(context.Context, string, fs.FileInfo) error) {
		if root == "" {
			return
		}
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if p == root && errors.Is(err, fs.ErrNotExist) {
					return fs.SkipAll
				}
				errs = append(errs, err)
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if d.IsDir() || !d.Type().IsRegular() || !match(d.Name()) {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				errs = append(errs, err)
				return nil
			}
			if err := do(ctx, p, fi); err != nil {
				errs = append(errs, err)
			}
			return nil
		})
		if err != nil {
			errs = append(errs, err)
		}
	}
	isClaude := func(n string) bool { return strings.HasSuffix(n, ".jsonl") }
	isCodex := func(n string) bool { return strings.HasSuffix(n, ".jsonl") || strings.HasSuffix(n, ".jsonl.zst") }
	walk(src.ClaudeDir, isClaude, in.claudeFile)
	walk(src.CodexDir, isCodex, in.codexFile)
	if src.RunLogs != "" {
		runs, err := knownRuns(ctx, db)
		if err != nil {
			errs = append(errs, err)
		}
		ents, err := os.ReadDir(src.RunLogs)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
		for _, e := range ents {
			r, ok := runs[e.Name()]
			if !e.IsDir() || !ok { // a link is not a dir here; unknown runs are skipped
				continue
			}
			in.scope = &r
			switch r.tool {
			case ToolClaude:
				walk(filepath.Join(src.RunLogs, e.Name(), "claude"), isClaude, in.claudeFile)
			case ToolCodex:
				walk(filepath.Join(src.RunLogs, e.Name(), "codex"), isCodex, in.codexFile)
			}
		}
		in.scope = nil
	}
	if ctx.Err() != nil {
		return in.stats, ctx.Err()
	}
	return in.stats, errors.Join(errs...)
}

// knownRuns maps the run ids in the state DB to their tool and session.
func knownRuns(ctx context.Context, db *state.DB) (map[string]runScope, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, tool, session FROM runs`)
	if err != nil {
		return nil, fmt.Errorf("runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]runScope{}
	for rows.Next() {
		var r runScope
		if err := rows.Scan(&r.id, &r.tool, &r.session); err != nil {
			return nil, fmt.Errorf("runs: %w", err)
		}
		out[r.id] = r
	}
	return out, rows.Err()
}

// scoped keeps what a run's logs may contribute (all records outside a
// run): a Claude run's own session only, each key prefixed with the run.
func (in *ingester) scoped(recs []Record, stale []string) ([]Record, []string) {
	sc := in.scope
	if sc == nil {
		return recs, stale
	}
	prefix := "run:" + sc.id + ":"
	out := recs[:0]
	for _, r := range recs {
		if sc.tool == ToolClaude && (sc.session == "" || r.Session != sc.session) {
			continue
		}
		r.MsgKey = prefix + r.MsgKey
		out = append(out, r)
	}
	scopedStale := make([]string, 0, len(stale))
	for _, k := range stale {
		scopedStale = append(scopedStale, prefix+k)
	}
	return out, scopedStale
}

// openLog opens a log file without following a link and without blocking
// on a FIFO, and returns it with its own stat (the walk's may be stale).
func openLog(path string) (*os.File, fs.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", path)
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

func (in *ingester) loadFiles(ctx context.Context) error {
	in.files = map[string]fileState{}
	rows, err := in.db.QueryContext(ctx, `SELECT path, offset, size, mtime FROM usage_files`)
	if err != nil {
		return fmt.Errorf("load usage files: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p string
		var s fileState
		if err := rows.Scan(&p, &s.offset, &s.size, &s.mtime); err != nil {
			return fmt.Errorf("scan usage files: %w", err)
		}
		in.files[p] = s
	}
	return rows.Err()
}

func (in *ingester) claudeFile(ctx context.Context, path string, fi fs.FileInfo) error {
	size, mtime := fi.Size(), fi.ModTime().UnixNano()
	st := in.files[path]
	if st.size == size && st.mtime == mtime && st.offset <= size {
		return nil
	}
	f, ofi, err := openLog(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	size, mtime = ofi.Size(), ofi.ModTime().UnixNano()
	offset := st.offset
	if offset > size { // rewritten or truncated: start over
		offset = 0
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return fmt.Errorf("seek %s: %w", path, err)
	}
	br := bufio.NewReaderSize(f, 1<<20)
	var recs []Record
	consumed := offset
	for {
		line, err := readLine(br)
		if len(line) > 0 && line[len(line)-1] == '\n' {
			consumed += int64(len(line))
			if r, ok := ParseClaudeLine(line); ok {
				recs = append(recs, r)
			}
		}
		// An unterminated last line is left for the next run.
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
	}
	in.stats.Files++
	recs, _ = in.scoped(recs, nil)
	return in.store(ctx, path, fileState{offset: consumed, size: size, mtime: mtime}, recs)
}

func (in *ingester) codexFile(ctx context.Context, path string, fi fs.FileInfo) error {
	size, mtime := fi.Size(), fi.ModTime().UnixNano()
	if st, ok := in.files[path]; ok && st.size == size && st.mtime == mtime {
		return nil
	}
	parsed, perr := parseCodexFile(path)
	recs, stale := in.scoped(parsed.recs, parsed.skipped)
	in.stats.Files++
	// A truncated stream (session still being written) keeps what was read;
	// the file is re-parsed once it changes. Rows an older parser stored for
	// repeated token_count events are removed.
	if err := in.store(ctx, path, fileState{offset: size, size: size, mtime: mtime}, recs, stale...); err != nil {
		return err
	}
	// The plan limits of this machine's Codex (its own sessions, or on the
	// server the runs' logs): the newest reading of any file wins.
	if parsed.limits != nil {
		if err := planlimits.Record(in.db, *parsed.limits, time.Now()); err != nil && !errors.Is(err, planlimits.ErrImplausible) {
			return err
		}
	}
	if perr != nil && !errors.Is(perr, io.ErrUnexpectedEOF) {
		return perr
	}
	return nil
}

func (in *ingester) project(cwd string) string {
	if p, ok := in.projects[cwd]; ok {
		return p
	}
	p := in.resolve(cwd)
	in.projects[cwd] = p
	return p
}

type sessAgg struct {
	first, last      time.Time
	cwd, model, proj string
}

// store upserts recs, the touched sessions and the file state in one
// transaction. Codex usage rows keyed by stale are deleted first.
func (in *ingester) store(ctx context.Context, path string, fst fileState, recs []Record, stale ...string) error {
	tx, err := in.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, k := range stale {
		if _, err := tx.ExecContext(ctx, `DELETE FROM usage WHERE tool = ? AND msg_key = ?`, ToolCodex, k); err != nil {
			return fmt.Errorf("delete repeated usage: %w", err)
		}
	}
	sessions := map[[2]string]*sessAgg{}
	var order [][2]string
	if len(recs) > 0 {
		ins, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO usage
			(tool, session, msg_key, project_id, model, ts, input, output, cache_write5m, cache_write1h, cache_read)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer func() { _ = ins.Close() }()
		for _, r := range recs {
			proj := in.project(r.CWD)
			if _, err := ins.ExecContext(ctx, r.Tool, r.Session, r.MsgKey, proj, r.Model, r.TS.Unix(),
				r.Input, r.Output, r.CacheWrite5m, r.CacheWrite1h, r.CacheRead); err != nil {
				return fmt.Errorf("insert usage: %w", err)
			}
			k := [2]string{r.Tool, r.Session}
			a := sessions[k]
			if a == nil {
				a = &sessAgg{first: r.TS, last: r.TS}
				sessions[k] = a
				order = append(order, k)
			}
			if r.TS.Before(a.first) {
				a.first = r.TS
			}
			if !r.TS.Before(a.last) {
				a.last, a.cwd, a.model, a.proj = r.TS, r.CWD, r.Model, proj
			}
		}
	}
	var adv []SessionInfo
	for _, k := range order {
		a := sessions[k]
		advanced, err := upsertSession(ctx, tx, k, a)
		if err != nil {
			return err
		}
		if advanced {
			adv = append(adv, SessionInfo{Tool: k[0], Session: k[1], ProjectID: a.proj, Model: a.model, Last: a.last})
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO usage_files (path, offset, size, mtime) VALUES (?,?,?,?)`,
		path, fst.offset, fst.size, fst.mtime); err != nil {
		return fmt.Errorf("save file state: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	in.files[path] = fst
	in.stats.Records += len(recs)
	for _, s := range adv {
		k := [2]string{s.Tool, s.Session}
		if i, ok := in.advanced[k]; ok {
			if s.Last.After(in.stats.NewSessions[i].Last) {
				in.stats.NewSessions[i] = s
			}
			continue
		}
		in.advanced[k] = len(in.stats.NewSessions)
		in.stats.NewSessions = append(in.stats.NewSessions, s)
	}
	return nil
}

// upsertSession merges a into the sessions row and reports whether its end advanced.
func upsertSession(ctx context.Context, tx *sql.Tx, k [2]string, a *sessAgg) (bool, error) {
	var started, ended int64
	err := tx.QueryRowContext(ctx, `SELECT started, ended FROM sessions WHERE tool=? AND session=?`, k[0], k[1]).
		Scan(&started, &ended)
	first, last := a.first.Unix(), a.last.Unix()
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx, `INSERT INTO sessions (tool, session, project_id, model, started, ended, cwd)
			VALUES (?,?,?,?,?,?,?)`, k[0], k[1], a.proj, a.model, first, last, a.cwd)
		return err == nil, err
	case err != nil:
		return false, err
	}
	if first < started {
		started = first
	}
	if last <= ended {
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET started=? WHERE tool=? AND session=?`, started, k[0], k[1])
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE sessions SET started=?, ended=?, project_id=?, model=?, cwd=?
		WHERE tool=? AND session=?`, started, last, a.proj, a.model, a.cwd, k[0], k[1])
	return err == nil, err
}

// sortedKeys is a small helper for deterministic map iteration.
func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
