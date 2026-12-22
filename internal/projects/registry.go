package projects

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/state"
)

// ErrNotFound is returned when no project matches.
var ErrNotFound = errors.New("project not found")

// ErrAmbiguous is returned when a name matches projects in several roots.
var ErrAmbiguous = errors.New("project name is ambiguous")

// Filter narrows List. Zero value lists everything.
type Filter struct {
	Track   *int
	Profile string
}

const cols = `id, path, name, profile, track, brain_note, git, remote`

// Sync upserts found projects. New rows take the found Track (TrackNew, or
// TrackIgnored for excluded-by-name dirs from Discover); existing rows keep
// Track and BrainNote and get path metadata refreshed; rows not in found are
// left untouched. Returns the number of rows inserted.
func Sync(db *state.DB, found []Project) (added int, err error) {
	added, _, err = SyncGuarded(db, found, nil)
	return added, err
}

// ProfileKept is a project whose stored profile is a work profile while the scan found it under a root
// that is not: the stored profile was kept.
type ProfileKept struct {
	ID, Name, Path string
	Stored, Found  string
}

// SyncGuarded is Sync that never turns a work project into a non-work one: when isWork says the stored
// profile is a work profile and the found one is not, the stored profile is kept (everything else about
// the row is refreshed) and the project is returned in kept. A wrong or reshuffled [[roots]] entry would
// otherwise un-hide a work project to Telegram and the agents; SetProfile is the explicit way. A nil
// isWork guards nothing.
func SyncGuarded(db *state.DB, found []Project, isWork func(profile string) bool) (added int, kept []ProfileKept, err error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, nil, fmt.Errorf("sync projects: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	now := time.Now().Unix()
	for _, p := range found {
		id := p.ID
		if id == "" {
			id = ID(p.Path)
		}
		res, err := tx.Exec(`INSERT INTO projects (id, path, name, profile, track, brain_note, git, remote, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO NOTHING`,
			id, p.Path, p.Name, p.Profile, p.Track, p.BrainNote, p.Git, p.Remote, now)
		if err != nil {
			return 0, nil, fmt.Errorf("sync %s: %w", p.Path, err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			added++
			continue
		}
		profile := p.Profile
		if isWork != nil {
			var stored string
			if err := tx.QueryRow(`SELECT profile FROM projects WHERE id = ?`, id).Scan(&stored); err != nil {
				return 0, nil, fmt.Errorf("sync %s: %w", p.Path, err)
			}
			if stored != p.Profile && isWork(stored) && !isWork(p.Profile) {
				kept = append(kept, ProfileKept{ID: id, Name: p.Name, Path: p.Path, Stored: stored, Found: p.Profile})
				profile = stored
			}
		}
		if _, err := tx.Exec(`UPDATE projects SET path = ?, name = ?, profile = ?, git = ?, remote = ?, updated_at = ? WHERE id = ?`,
			p.Path, p.Name, profile, p.Git, p.Remote, now, id); err != nil {
			return 0, nil, fmt.Errorf("sync %s: %w", p.Path, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, fmt.Errorf("sync projects: %w", err)
	}
	return added, kept, nil
}

// ProfileConflicts lists the stored projects a scan of found would leave at their work profile although
// the roots now say otherwise (what SyncGuarded keeps), without changing anything.
func ProfileConflicts(db *state.DB, found []Project, isWork func(profile string) bool) ([]ProfileKept, error) {
	var out []ProfileKept
	for _, p := range found {
		id := p.ID
		if id == "" {
			id = ID(p.Path)
		}
		var stored string
		switch err := db.QueryRow(`SELECT profile FROM projects WHERE id = ?`, id).Scan(&stored); {
		case errors.Is(err, sql.ErrNoRows):
			continue
		case err != nil:
			return nil, err
		}
		if stored != p.Profile && isWork(stored) && !isWork(p.Profile) {
			out = append(out, ProfileKept{ID: id, Name: p.Name, Path: p.Path, Stored: stored, Found: p.Profile})
		}
	}
	return out, nil
}

// SetProfile sets a project's profile: the explicit way to change a work project's profile, which a scan
// never does.
func SetProfile(db *state.DB, id, profile string) error {
	return update(db, id, `UPDATE projects SET profile = ?, updated_at = ? WHERE id = ?`, profile, time.Now().Unix(), id)
}

// List returns registered projects ordered by profile then name.
func List(db *state.DB, f Filter) ([]Project, error) {
	q := `SELECT ` + cols + ` FROM projects`
	var where []string
	var args []any
	if f.Track != nil {
		where = append(where, "track = ?")
		args = append(args, *f.Track)
	}
	if f.Profile != "" {
		where = append(where, "profile = ?")
		args = append(args, f.Profile)
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY profile, name"
	return query(db, q, args...)
}

// Get finds a project by ID, absolute path or name. A name present in more
// than one root returns ErrAmbiguous.
func Get(db *state.DB, idOrName string) (Project, error) {
	ps, err := query(db, `SELECT `+cols+` FROM projects WHERE id = ? OR path = ?`, idOrName, idOrName)
	if err != nil {
		return Project{}, err
	}
	if len(ps) == 0 {
		ps, err = query(db, `SELECT `+cols+` FROM projects WHERE name = ? ORDER BY profile`, idOrName)
		if err != nil {
			return Project{}, err
		}
	}
	switch len(ps) {
	case 0:
		return Project{}, fmt.Errorf("%w: %s", ErrNotFound, idOrName)
	case 1:
		return ps[0], nil
	default:
		return Project{}, fmt.Errorf("%w: %s (use the id)", ErrAmbiguous, idOrName)
	}
}

// SetTrack sets the track state (TrackNew, TrackTracked, TrackIgnored).
func SetTrack(db *state.DB, id string, track int) error {
	if track < TrackNew || track > TrackIgnored {
		return fmt.Errorf("invalid track state %d", track)
	}
	return update(db, id, `UPDATE projects SET track = ?, updated_at = ? WHERE id = ?`, track, time.Now().Unix(), id)
}

// SetBrainNote stores the vault-relative path of the project's brain note.
func SetBrainNote(db *state.DB, id, note string) error {
	return update(db, id, `UPDATE projects SET brain_note = ?, updated_at = ? WHERE id = ?`, note, time.Now().Unix(), id)
}

// ForPath returns the registered project containing path (see ForPathIn).
func ForPath(db *state.DB, path string) (Project, bool) {
	ps, err := List(db, Filter{})
	if err != nil {
		return Project{}, false
	}
	return ForPathIn(ps, path)
}

// ForPathIn returns the project whose Path equals path or is its ancestor,
// preferring the longest Path. Matching respects path separators, so /a/foo
// does not match /a/foobar.
func ForPathIn(list []Project, path string) (Project, bool) {
	if path == "" {
		return Project{}, false
	}
	if p, ok := forPathIn(list, path, false); ok {
		return p, true
	}
	// Retry with symlinks resolved on both sides (/var vs /private/var on macOS).
	return forPathIn(list, resolveExisting(path), true)
}

// resolveExisting resolves symlinks in the longest existing prefix of path.
func resolveExisting(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for cur := path; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return path
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func forPathIn(list []Project, path string, resolve bool) (Project, bool) {
	path = filepath.Clean(path)
	var best Project
	bestLen := -1
	for _, p := range list {
		if p.Path == "" {
			continue
		}
		pp := filepath.Clean(p.Path)
		if resolve {
			pp = resolveExisting(pp)
		}
		if path != pp && !strings.HasPrefix(path, strings.TrimSuffix(pp, string(filepath.Separator))+string(filepath.Separator)) {
			continue
		}
		if len(pp) > bestLen {
			best, bestLen = p, len(pp)
		}
	}
	return best, bestLen >= 0
}

func update(db *state.DB, id, q string, args ...any) error {
	res, err := db.Exec(q, args...)
	if err != nil {
		return fmt.Errorf("update project %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return nil
}

func query(db *state.DB, q string, args ...any) ([]Project, error) {
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("query projects: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Project
	for rows.Next() {
		var p Project
		var bn sql.NullString
		if err := rows.Scan(&p.ID, &p.Path, &p.Name, &p.Profile, &p.Track, &bn, &p.Git, &p.Remote); err != nil {
			return nil, fmt.Errorf("scan project: %w", err)
		}
		p.BrainNote = bn.String
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("query projects: %w", err)
	}
	return out, nil
}

// OutsideRoots lists the projects that are new or tracked and whose folder is under none of roots:
// what a narrowed or replaced [[roots]] list leaves behind. A scan never touches them (Sync leaves rows
// it does not find alone) and nothing here changes them; the caller warns so the owner can add the root
// back.
func OutsideRoots(db *state.DB, roots []config.Root) ([]Project, error) {
	all, err := List(db, Filter{})
	if err != nil {
		return nil, err
	}
	var out []Project
	for _, p := range all {
		if p.Track == TrackIgnored || underAny(p.Path, roots) {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func underAny(path string, roots []config.Root) bool {
	within := func(root, dir string) bool {
		rel, err := filepath.Rel(root, dir)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	clean := filepath.Clean(path)
	real := resolveExisting(clean)
	for _, r := range roots {
		root := filepath.Clean(config.Expand(r.Path))
		if within(root, clean) || within(resolveExisting(root), real) {
			return true
		}
	}
	return false
}

// SuggestRoots proposes the [[roots]] entries that would cover ps: the parent folder of every project,
// with the profile its projects carry (the first one when they differ), sorted by path.
func SuggestRoots(ps []Project) []config.Root {
	seen := map[string]bool{}
	var out []config.Root
	for _, p := range ps {
		dir := filepath.Dir(p.Path)
		if seen[dir] {
			continue
		}
		seen[dir] = true
		out = append(out, config.Root{Path: dir, Profile: p.Profile})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}
