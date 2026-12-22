package satellite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"baton/internal/agents"
	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/planlimits"
	"baton/internal/projects"
	"baton/internal/review"
	"baton/internal/settings"
	"baton/internal/state"
	"baton/internal/usage"
)

// Settings keys of the Exporter's cursors.
const (
	keyExportUsage = "sat_export_usage_rowid"
	keyExportBrain = "sat_export_brain_id"
)

// runKeep is how long a run is still exported after it ended or its state last changed (liveRun).
const runKeep = 7 * 24 * time.Hour

// Exporter turns what the Mac records locally into outbox items for the
// server (satellite role): new usage rows and brain events (by cursor; the
// first export starts at the current end, history is not replayed), changed
// live sessions, and the projects, backlog items, runs and gate results of
// mac-homed projects. Each change goes out once while the process runs; a
// restart sends the current state once more (the server keeps the latest).
//
// Server-homed projects send no backlog, runs or gates: the server has
// them. A work project with uploads off sends nothing from here (its
// totals go out from Client.Push); Redact checks again at send time. A
// session outside any project keeps its last action and item only when its
// directory is under a private root of Cfg.Roots: one in a work root, or
// anywhere unknown, may name work files.
type Exporter struct {
	DB   *state.DB
	Cfg  config.Config
	Sink Sink
	Now  func() time.Time
	// Prices prices the sessions; nil = the table at config.PricesPath().
	Prices func() (usage.Prices, error)
	// Setup returns the names of the Mac's current setup problems (nil = not reported).
	Setup func() []string

	mu   sync.Mutex
	sent map[string]string // key -> hash of the last export
	// files caches the changed files of runs in review, per run id and
	// state, so git runs once per run, not on every export.
	files map[string][]FileStat
}

// runFiles returns the names and line counts of the files a run in review
// changed (never the diff), for the server's review panel.
func (x *Exporter) runFiles(r dispatch.Run) []FileStat {
	if r.State != dispatch.StateReview {
		return nil
	}
	if x.files == nil {
		x.files = map[string][]FileStat{}
	}
	key := r.ID + "/" + r.State
	if fs, ok := x.files[key]; ok {
		return fs
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stats, err := review.FileStats(ctx, x.DB, r.ProjectID, r.ItemID)
	if err != nil {
		return nil // retried on the next export
	}
	out := make([]FileStat, 0, len(stats))
	for _, f := range stats {
		out = append(out, FileStat{Path: f.Path, Added: f.Added, Deleted: f.Deleted})
	}
	x.files[key] = out
	return out
}

func (x *Exporter) now() time.Time {
	if x.Now != nil {
		return x.Now()
	}
	return time.Now()
}

// Export enqueues everything that changed since the previous call.
func (x *Exporter) Export() error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.sent == nil {
		x.sent = map[string]string{}
	}
	scopes := map[string]bool{} // project id -> content may go up
	allowed := func(projectID string) bool {
		if projectID == "" {
			return true
		}
		ok, seen := scopes[projectID]
		if !seen {
			ok = x.contentAllowed(projectID)
			scopes[projectID] = ok
		}
		return ok
	}
	return errors.Join(x.usage(allowed), x.brainEvents(allowed), x.sessions(allowed), x.projects(), x.planLimits(), x.setup())
}

// setup tells the server which setup problems this Mac has, when that list changed (names only).
func (x *Exporter) setup() error {
	if x.Setup == nil {
		return nil
	}
	p := SetupPayload{Problems: x.Setup()}
	if p.Problems == nil {
		p.Problems = []string{}
	}
	if !x.changed("setup", p) {
		return nil
	}
	return x.Sink.Enqueue(KindSetup, p)
}

// planLimits exports this Mac's own plan-limit readings when they changed
// (the server's, stored here as source "server", never go back).
func (x *Exporter) planLimits() error {
	list, err := planlimits.Local(x.DB)
	if err != nil {
		return fmt.Errorf("export plan limits: %w", err)
	}
	for _, r := range list {
		if x.changed("plan_limit/"+r.Tool+"/"+r.LimitID, r) {
			if err := x.Sink.Enqueue(KindPlanLimit, r); err != nil {
				return err
			}
		}
	}
	return nil
}

// contentAllowed reports whether a project's rows may leave the Mac: not a
// work project with uploads off. An unknown project may (Redact drops it
// at send time when it turns out to be unknown there too).
func (x *Exporter) contentAllowed(projectID string) bool {
	p, err := projects.Get(x.DB, projectID)
	if err != nil || !x.Cfg.IsWork(p.Profile) {
		return err == nil || errors.Is(err, projects.ErrNotFound)
	}
	h, err := GetHome(x.DB, p.ID)
	return err == nil && h.Upload
}

// changed reports whether v differs from what was last exported under key,
// and records it.
func (x *Exporter) changed(key string, v any) bool {
	b, err := json.Marshal(v)
	if err != nil {
		return false
	}
	sum := sha256.Sum256(b)
	h := hex.EncodeToString(sum[:])
	if x.sent[key] == h {
		return false
	}
	x.sent[key] = h
	return true
}

// cursor reads an export cursor; ok=false on the first export, when it is
// set to the table's current end.
func (x *Exporter) cursor(key, endQuery string) (int64, bool, error) {
	if v := settings.Get(x.DB, key, ""); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		return n, err == nil, err
	}
	var end int64
	if err := x.DB.QueryRow(endQuery).Scan(&end); err != nil {
		return 0, false, err
	}
	return end, false, settings.Set(x.DB, key, strconv.FormatInt(end, 10))
}

// ExportedUsageRowid is the usage rowid the exporter has sent up to. ok is false when the
// export has not started (no cursor yet): nothing is known to be sent.
func ExportedUsageRowid(db *state.DB) (int64, bool) {
	n, err := strconv.ParseInt(settings.Get(db, keyExportUsage, ""), 10, 64)
	return n, err == nil
}

func (x *Exporter) usage(allowed func(string) bool) error {
	cur, ok, err := x.cursor(keyExportUsage, `SELECT COALESCE(MAX(rowid), 0) FROM usage`)
	if err != nil || !ok {
		return err
	}
	for {
		rows, err := x.DB.Query(`SELECT rowid, tool, session, msg_key, project_id, model, ts, input, output, cache_write5m, cache_write1h, cache_read
			FROM usage WHERE rowid > ? ORDER BY rowid LIMIT 1000`, cur)
		if err != nil {
			return fmt.Errorf("export usage: %w", err)
		}
		var batch []UsagePayload
		last := cur
		for rows.Next() {
			var u UsagePayload
			if err := rows.Scan(&last, &u.Tool, &u.Session, &u.MsgKey, &u.ProjectID, &u.Model, &u.TS,
				&u.Input, &u.Output, &u.CacheWrite5m, &u.CacheWrite1h, &u.CacheRead); err != nil {
				_ = rows.Close()
				return fmt.Errorf("export usage: %w", err)
			}
			batch = append(batch, u)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("export usage: %w", err)
		}
		for _, u := range batch {
			if allowed(u.ProjectID) {
				if err := x.Sink.Enqueue(KindUsage, u); err != nil {
					return err
				}
			}
		}
		if last == cur {
			return nil
		}
		cur = last
		if err := settings.Set(x.DB, keyExportUsage, strconv.FormatInt(cur, 10)); err != nil {
			return err
		}
	}
}

func (x *Exporter) brainEvents(allowed func(string) bool) error {
	cur, ok, err := x.cursor(keyExportBrain, `SELECT COALESCE(MAX(id), 0) FROM brain_events`)
	if err != nil || !ok {
		return err
	}
	rows, err := x.DB.Query(`SELECT id, ts, tool, session, project_id, op, target FROM brain_events
		WHERE id > ? AND origin = 'session' ORDER BY id LIMIT 5000`, cur)
	if err != nil {
		return fmt.Errorf("export brain events: %w", err)
	}
	var batch []BrainEventPayload
	last := cur
	for rows.Next() {
		var b BrainEventPayload
		if err := rows.Scan(&b.ID, &b.TS, &b.Tool, &b.Session, &b.ProjectID, &b.Op, &b.Target); err != nil {
			_ = rows.Close()
			return fmt.Errorf("export brain events: %w", err)
		}
		last = b.ID
		batch = append(batch, b)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("export brain events: %w", err)
	}
	for _, b := range batch {
		if allowed(b.ProjectID) {
			if err := x.Sink.Enqueue(KindBrainEvent, b); err != nil {
				return err
			}
		}
	}
	if last == cur {
		return nil
	}
	return settings.Set(x.DB, keyExportBrain, strconv.FormatInt(last, 10))
}

func (x *Exporter) sessions(allowed func(string) bool) error {
	prices := x.Prices
	if prices == nil {
		prices = func() (usage.Prices, error) { return usage.LoadPrices(config.PricesPath()) }
	}
	pr, err := prices()
	if err != nil {
		return fmt.Errorf("export sessions: price table: %w", err)
	}
	list, err := agents.ListWith(x.DB, x.now(), 24*time.Hour, pr)
	if err != nil {
		return fmt.Errorf("export sessions: %w", err)
	}
	for _, s := range list {
		if !allowed(s.ProjectID) {
			continue
		}
		p := SessionPayload{Tool: s.Tool, Session: s.Session, ProjectID: s.ProjectID, Project: s.Project, ItemID: s.ItemID,
			Model: s.Model, State: s.State, StateSince: s.StateSince.Unix(), LastAction: safeAction(s.LastAction),
			LastSeen: s.LastSeen.Unix(), Origin: s.Origin, USD: s.USD}
		if s.ProjectID == "" && x.rootProfile(s.Cwd) != "private" {
			p.LastAction, p.ItemID, p.Project = "", "", ""
		}
		if x.changed("session/"+s.Tool+"/"+s.Session, p) {
			if err := x.Sink.Enqueue(KindSession, p); err != nil {
				return err
			}
		}
	}
	return nil
}

// rootProfile is the profile of the configured root containing dir ("" =
// none, or dir unknown).
func (x *Exporter) rootProfile(dir string) string {
	if dir == "" || !filepath.IsAbs(dir) {
		return ""
	}
	best, profile := -1, ""
	for _, r := range x.Cfg.Roots {
		rel, err := filepath.Rel(r.Path, filepath.Clean(dir))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if len(r.Path) > best { // the innermost root wins
			best, profile = len(r.Path), r.Profile
		}
	}
	return profile
}

// safeAction cuts a last action that names a path to its tool word.
func safeAction(a string) string {
	if !strings.ContainsAny(a, `/\`) {
		return a
	}
	if f := strings.Fields(a); len(f) > 0 {
		return f[0]
	}
	return ""
}

// projects exports the mac-homed projects with their items, runs and gate
// results.
func (x *Exporter) projects() error {
	all, err := projects.List(x.DB, projects.Filter{})
	if err != nil {
		return fmt.Errorf("export projects: %w", err)
	}
	var list []projects.Project
	known := make([]string, 0, len(all))
	for _, p := range all {
		known = append(known, p.ID)
		if p.Track == projects.TrackTracked {
			list = append(list, p)
		}
	}
	runs, err := dispatch.ListRuns(x.DB)
	if err != nil {
		return fmt.Errorf("export runs: %w", err)
	}
	prev := x.exportedBefore(known)
	var errs []error
	current := map[string]bool{}
	for _, p := range list {
		h, err := GetHome(x.DB, p.ID)
		if err != nil {
			errs = append(errs, err)
			current[p.ID] = true // unknown now: never withdraw on an error
			continue
		}
		if h.Home == HomeServer || (x.Cfg.IsWork(p.Profile) && !h.Upload) {
			continue
		}
		current[p.ID] = true
		// A project that comes back (uploads on again, tracked again) was
		// withdrawn: send all of it again.
		if err := x.project(p, h, runs, !slices.Contains(prev, p.ID)); err != nil {
			errs = append(errs, fmt.Errorf("export %s: %w", p.Name, err))
		}
	}
	errs = append(errs, x.withdraw(prev, current), x.withdrawPseudonyms(all))
	return errors.Join(errs...)
}

// keyWithdrawnPseudonyms keeps the pseudonyms this Mac has told the server
// to forget, so each is withdrawn once per transition, across restarts.
const keyWithdrawnPseudonyms = "sat_withdrawn_pseudonyms"

// withdrawPseudonyms tells the server to forget the totals it holds under a
// pseudonym once the project no longer sends them under it: uploads on (its
// totals go under the real id now), untracked, no longer work or removed.
// Without it the server lists <work>-<n> next to the real project. A
// pseudonym is withdrawn once; when its project is pseudonymous again
// (uploads off, tracked) the record is dropped, so the next transition
// withdraws again. Without a record every pseudonym that no longer applies
// is withdrawn: an older build may have left any of them on the server.
// The payload names the pseudonym only, never the project behind it.
func (x *Exporter) withdrawPseudonyms(all []projects.Project) error {
	rows, err := x.DB.Query(`SELECT key, local_id FROM project_keys WHERE device = ? ORDER BY key`, pseudonymDevice)
	if err != nil {
		return fmt.Errorf("withdraw pseudonyms: %w", err)
	}
	type pair struct{ pseudonym, projectID string }
	var keys []pair
	for rows.Next() {
		var k pair
		if err := rows.Scan(&k.pseudonym, &k.projectID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("withdraw pseudonyms: %w", err)
		}
		keys = append(keys, k)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("withdraw pseudonyms: %w", err)
	}
	byID := make(map[string]projects.Project, len(all))
	for _, p := range all {
		byID[p.ID] = p
	}
	raw := settings.Get(x.DB, keyWithdrawnPseudonyms, "")
	var done []string
	_ = json.Unmarshal([]byte(raw), &done) // a broken record: start over
	withdrawn := map[string]bool{}
	for _, ps := range done {
		withdrawn[ps] = true
	}
	changed := raw == ""
	var errs []error
	for _, k := range keys {
		if !isPseudonym(x.Cfg.WorkProfile(), k.pseudonym) {
			continue
		}
		p, known := byID[k.projectID]
		pseudonymous := known && p.Track == projects.TrackTracked && x.Cfg.IsWork(p.Profile)
		if pseudonymous {
			h, err := GetHome(x.DB, p.ID)
			if err != nil {
				errs = append(errs, err) // unknown now: never withdraw on an error
				continue
			}
			pseudonymous = !h.Upload
		}
		switch {
		case pseudonymous && withdrawn[k.pseudonym]:
			delete(withdrawn, k.pseudonym) // sends totals under it again
			changed = true
		case !pseudonymous && !withdrawn[k.pseudonym]:
			if err := x.Sink.Enqueue(KindWithdraw, WithdrawPayload{Withdraw: k.pseudonym, Reason: "no longer sent"}); err != nil {
				errs = append(errs, fmt.Errorf("withdraw %s: %w", k.pseudonym, err))
				continue
			}
			withdrawn[k.pseudonym] = true
			changed = true
		}
	}
	if changed {
		list := make([]string, 0, len(withdrawn))
		for ps := range withdrawn {
			list = append(list, ps)
		}
		sort.Strings(list)
		b, err := json.Marshal(list)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		if err := settings.Set(x.DB, keyWithdrawnPseudonyms, string(b)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// keyExported keeps the ids of the projects this Mac has sent to the
// server, so it can withdraw them when they stop being sent (uploads off,
// untracked, removed, moved), across restarts.
const keyExported = "sat_exported_projects"

// exportedBefore returns the projects exported before. Without a record
// (the first run of a build that keeps one, or a broken record) every
// project the Mac knows counts: an older build may have sent any of them,
// and the server must not keep what is no longer sent.
func (x *Exporter) exportedBefore(known []string) []string {
	var prev []string
	raw := settings.Get(x.DB, keyExported, "")
	if raw == "" || json.Unmarshal([]byte(raw), &prev) != nil {
		return slices.Clone(known)
	}
	return prev
}

// withdraw tells the server to forget each project exported before (prev)
// that is not exported now, and remembers the current set. A project moved
// to the server is withdrawn as moved: its run history stays.
func (x *Exporter) withdraw(prev []string, current map[string]bool) error {
	for _, id := range prev {
		if current[id] {
			continue
		}
		w := WithdrawPayload{Withdraw: id, Reason: "no longer sent"}
		if h, err := GetHome(x.DB, id); err == nil && h.Home == HomeServer {
			w.Moved, w.Reason = true, "moved to the server"
		}
		if err := x.Sink.Enqueue(KindWithdraw, w); err != nil {
			return fmt.Errorf("withdraw %s: %w", id, err)
		}
	}
	ids := make([]string, 0, len(current))
	for id := range current {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	prev = slices.Clone(prev)
	sort.Strings(prev)
	if slices.Equal(ids, prev) && settings.Get(x.DB, keyExported, "") != "" {
		return nil
	}
	b, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	return settings.Set(x.DB, keyExported, string(b))
}

func (x *Exporter) project(p projects.Project, h ProjectHome, runs []dispatch.Run, force bool) error {
	send := func(kind, key string, v any) error {
		// The upload switch is part of the key, so switching it sends again;
		// force sends a returning project again in full.
		if x.changed(fmt.Sprintf("%s/%s/%t", kind, key, h.Upload), v) || force {
			return x.Sink.Enqueue(kind, v)
		}
		return nil
	}
	if err := send(KindProject, p.ID, ProjectPayload{ProjectID: p.ID, Name: p.Name, Profile: p.Profile, Home: "mac", Upload: h.Upload, Work: x.Cfg.IsWork(p.Profile)}); err != nil {
		return err
	}
	if doc, err := backlog.OpenStore(p.Path).Load(); err == nil {
		for _, it := range doc.Items() {
			ip := ItemPayload{ProjectID: p.ID, ID: it.ID, Title: it.Title, Status: it.Status.Title(), Owner: it.Owner,
				Size: it.Size, Priority: it.Priority, Tags: it.Tags}
			for _, n := range it.Notes {
				ip.Notes = append(ip.Notes, NotePayload{Key: n.Key, Text: n.Text})
			}
			if err := send(KindItem, p.ID+"/"+it.ID, ip); err != nil {
				return err
			}
		}
	}
	cutoff := x.now().Add(-runKeep)
	for _, r := range runs {
		if r.ProjectID != p.ID || !liveRun(r, cutoff) {
			continue
		}
		rp := runPayload(r, p.Name)
		rp.Files = x.runFiles(r)
		if err := send(KindRun, r.ID, rp); err != nil {
			return err
		}
	}
	g, ok, err := lastGate(x.DB, p.ID)
	if err != nil || !ok {
		return err
	}
	return send(KindGate, p.ID, g)
}

// lastGate returns the latest gate run of a project, without its output.
func lastGate(db *state.DB, projectID string) (GatePayload, bool, error) {
	g := GatePayload{ProjectID: projectID, Passed: true}
	rows, err := db.Query(`SELECT ts, mode, check_name, ok, blocking, skipped FROM gate_runs
		WHERE project_id = ? AND ts = (SELECT MAX(ts) FROM gate_runs WHERE project_id = ?) ORDER BY id`, projectID, projectID)
	if err != nil {
		return g, false, fmt.Errorf("export gate: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		var ok, blocking, skipped bool
		if err := rows.Scan(&g.At, &g.Mode, &name, &ok, &blocking, &skipped); err != nil {
			return g, false, fmt.Errorf("export gate: %w", err)
		}
		st := "ok"
		switch {
		case skipped:
			st = "skipped"
		case !ok:
			st = "failed"
			if blocking {
				g.Passed = false
			}
		}
		g.Checks = append(g.Checks, GateCheck{Check: name, Status: st})
	}
	return g, len(g.Checks) > 0, rows.Err()
}
