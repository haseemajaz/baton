package web

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"baton/internal/agents"
	"baton/internal/alerts"
	"baton/internal/config"
	"baton/internal/connectors"
	"baton/internal/notify"
	"baton/internal/satellite"
	"baton/internal/settings"
)

// sessionWindow is how far back GET /api/agents and the derived views look.
const sessionWindow = 24 * time.Hour

type agentJSON struct {
	Tool       string  `json:"tool"`
	Session    string  `json:"session"`
	ProjectID  string  `json:"project_id"`
	Project    string  `json:"project"`
	ItemID     string  `json:"item_id"`
	Model      string  `json:"model"`
	State      string  `json:"state"`
	StateSince string  `json:"state_since"`
	LastAction string  `json:"last_action"`
	LastSeen   string  `json:"last_seen"`
	Origin     string  `json:"origin"`
	USD        float64 `json:"usd"`
	// Source is vm, mac or dispatch (server and satellite roles only).
	Source string `json:"source,omitempty"`
	// Where names the machine the session runs on: VM, or the satellite's
	// device name (server and satellite roles only).
	Where string `json:"where,omitempty"`
}

type waitingJSON struct {
	Tool       string `json:"tool"`
	Session    string `json:"session"`
	ProjectID  string `json:"project_id"`
	Project    string `json:"project"`
	State      string `json:"state"`
	StateSince string `json:"state_since"`
	LastAction string `json:"last_action"`
}

type projectAgentJSON struct {
	Tool  string `json:"tool"`
	State string `json:"state"`
	Model string `json:"model"`
}

func (s *Server) sessions(now time.Time) ([]agents.Session, error) {
	return agents.ListWith(s.DB, now, sessionWindow, s.Prices)
}

// waitsForOwner reports whether a session waits for the owner: approval, or
// waiting (idle is derived after 30 min). Dispatched runs (`claude -p`,
// `codex exec`) cannot be answered, so they never count.
func waitsForOwner(a agents.Session) bool {
	if strings.HasPrefix(a.Origin, "dispatch:") {
		return false
	}
	return a.State == agents.StateApproval || a.State == agents.StateWaiting
}

func (s *Server) agentsList(w http.ResponseWriter, _ *http.Request) {
	now := s.now()
	list, err := s.sessions(now)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]agentJSON, 0, len(list))
	for _, a := range list {
		out = append(out, agentJSON{Tool: a.Tool, Session: a.Session, ProjectID: a.ProjectID, Project: a.Project, ItemID: a.ItemID,
			Model: a.Model, State: a.State, StateSince: rfcOr(a.StateSince), LastAction: a.LastAction, LastSeen: rfcOr(a.LastSeen),
			Origin: a.Origin, USD: a.USD, Source: s.sessionSource(a.Origin), Where: s.roleWhere()})
	}
	if s.Cfg.Role == config.RoleServer {
		mac, err := s.macSessions(now)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		out = append(out, mac...)
		sort.SliceStable(out, func(i, j int) bool {
			a, b := out[i], out[j]
			if stateOrder[a.State] != stateOrder[b.State] {
				return stateOrder[a.State] < stateOrder[b.State]
			}
			return a.LastSeen > b.LastSeen // RFC 3339 UTC strings order like times
		})
	}
	writeJSON(w, map[string]any{"sessions": out})
}

var stateOrder = map[string]int{agents.StateApproval: 0, agents.StateWaiting: 1, agents.StateWorking: 2, agents.StateIdle: 3, agents.StateEnded: 4}

// sessionSource tells where a session of this machine runs: a dispatched
// run, else the VM (server role) or the Mac (satellite role). "" in the
// local role, where the field is left out.
func (s *Server) sessionSource(origin string) string {
	switch {
	case s.Cfg.Role != config.RoleServer && s.Cfg.Role != config.RoleSatellite:
		return ""
	case strings.HasPrefix(origin, "dispatch:"):
		return "dispatch"
	case s.Cfg.Role == config.RoleServer:
		return "vm"
	}
	return "mac"
}

// macSessions returns the satellites' sessions (server role) with the same
// derived states as local ones: silent for EndedAfter means ended, waiting
// for IdleAfter means idle.
func (s *Server) macSessions(now time.Time) ([]agentJSON, error) {
	list, err := satellite.MacSessions(s.DB, now.Add(-sessionWindow))
	if err != nil {
		return nil, err
	}
	out := make([]agentJSON, 0, len(list))
	for _, m := range list {
		since, seen := time.Unix(m.StateSince, 0), time.Unix(m.LastSeen, 0)
		st := m.State
		switch {
		case st != agents.StateEnded && now.Sub(seen) > agents.EndedAfter:
			st, since = agents.StateEnded, seen.Add(agents.EndedAfter)
		case st == agents.StateWaiting && now.Sub(since) > agents.IdleAfter:
			st, since = agents.StateIdle, since.Add(agents.IdleAfter)
		}
		source := "mac"
		if strings.HasPrefix(m.Origin, "dispatch:") {
			source = "dispatch"
		}
		out = append(out, agentJSON{Tool: m.Tool, Session: m.Session, ProjectID: m.ProjectID, Project: m.Project, ItemID: m.ItemID,
			Model: m.Model, State: st, StateSince: rfcOr(since), LastAction: m.LastAction, LastSeen: rfcOr(seen),
			Origin: m.Origin, USD: m.USD, Source: source, Where: m.Device})
	}
	return out, nil
}

// waiting returns the sessions that wait for the owner, approval first (the
// list is already ordered approval, waiting, ...).
func waiting(list []agents.Session) []waitingJSON {
	out := []waitingJSON{}
	for _, a := range list {
		if waitsForOwner(a) {
			out = append(out, waitingJSON{Tool: a.Tool, Session: a.Session, ProjectID: a.ProjectID, Project: a.Project,
				State: a.State, StateSince: rfcOr(a.StateSince), LastAction: a.LastAction})
		}
	}
	return out
}

// rfcOr formats t for fields the contract declares non-null (a zero time,
// never expected there, formats as year 1 rather than null).
func rfcOr(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// Runtime is what the serve loops report for GET /api/system. Safe for
// concurrent use; the zero value means nothing ran yet.
type Runtime struct {
	mu        sync.Mutex
	scan      time.Time
	ingest    time.Time
	ingestErr error
	spoolErr  error
	synced    time.Time
	syncErr   error
}

// Synced records a finished Forgejo sync round (server role) and whether
// every project synced.
func (r *Runtime) Synced(t time.Time, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.synced, r.syncErr = t, err
}

// syncSnapshot returns the last sync round and whether it succeeded (true
// before the first round).
func (r *Runtime) syncSnapshot() (time.Time, bool) {
	if r == nil {
		return time.Time{}, true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.synced, r.syncErr == nil
}

// Scanned records a finished project scan.
func (r *Runtime) Scanned(t time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scan = t
}

// Ingested records a usage ingest and its outcome.
func (r *Runtime) Ingested(t time.Time, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ingest, r.ingestErr = t, err
}

// Spooled records the outcome of the latest hook spool / Codex ingest.
func (r *Runtime) Spooled(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.spoolErr = err
}

func (r *Runtime) snapshot() (scan, ingest time.Time, ok bool) {
	if r == nil {
		return time.Time{}, time.Time{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.scan, r.ingest, !r.ingest.IsZero() && r.ingestErr == nil && r.spoolErr == nil
}

func (s *Server) claudeSettings() string {
	if s.ClaudeSettings != "" {
		return s.ClaudeSettings
	}
	return filepath.Join(config.Home(), ".claude", "settings.json")
}

func (s *Server) system(w http.ResponseWriter, _ *http.Request) {
	now := s.now()
	started := s.Started
	if started.IsZero() {
		started = now
	}
	scan, ing, ok := s.Runtime.snapshot()

	hs, err := agents.ClaudeHooksStatus(s.claudeSettings())
	installed := err == nil && len(hs.Missing) == 0
	spool := agents.SpoolPath(s.Cfg.DataDir)
	lastEvent := newest(spool, strings.TrimSuffix(spool, ".jsonl")+".1.jsonl")

	weekly := map[string]any{"next": nil, "last": nil, "last_ok": nil}
	if next, valid := nextWeekly(now, s.Cfg.RetroDay, s.Cfg.RetroTime); valid {
		weekly["next"] = rfc(next)
	}
	if last, lastOK, ran := weeklyLog(filepath.Join(s.Cfg.DataDir, "weekly.log")); ran {
		weekly["last"], weekly["last_ok"] = rfc(last), lastOK
	}

	disp := map[string]any{"enabled": s.Cfg.Dispatch.Enabled, "notify": notify.Enabled(s.DB, s.Cfg)}
	if st, err := s.dispatchState(now); err == nil {
		disp["paused"], disp["reason"] = st.Paused, st.Reason
	} else {
		disp["paused"] = settings.Bool(s.DB, settings.KeyDispatchPaused, false)
		disp["reason"] = "status unavailable: " + err.Error()
	}

	out := map[string]any{
		"serve":    map[string]any{"started": rfcOr(started), "version": s.Version},
		"scan":     map[string]any{"last": rfc(scan)},
		"ingest":   map[string]any{"last": rfc(ing), "ok": ok},
		"hooks":    map[string]any{"installed": installed, "last_event": rfc(lastEvent)},
		"weekly":   weekly,
		"dispatch": disp,
		// Installation names the UI needs: the @handle of human-owned items,
		// the Obsidian vault for links, and the work profile.
		"owner_handle": s.Cfg.Owner(), "vault_name": s.Cfg.Vault(), "work_profile": s.Cfg.WorkProfile(),
	}
	if s.Cfg.Role == config.RoleServer || s.Cfg.Role == config.RoleSatellite {
		out["links"], out["where"] = s.links(now), s.ownWhere()
	}
	if s.Cfg.Role == config.RoleServer {
		s.serverHealth(out)
	}
	// Current operational problems (a failed unit, a full disk). The key is
	// present only while there is one, so a healthy system's shape is unchanged.
	if act, err := alerts.Active(s.DB); err != nil {
		s.warn("alerts", err)
	} else if len(act) > 0 {
		list := make([]map[string]any, 0, len(act))
		for _, a := range act {
			list = append(list, map[string]any{"name": a.Name, "message": a.Message, "since": rfcOr(a.Since)})
		}
		out["alerts"] = list
	}
	writeJSON(w, out)
}

// serverHealth adds the server role's health items: Forgejo sync, Syncthing
// and the paired satellites.
func (s *Server) serverHealth(out map[string]any) {
	out["server"] = map[string]any{"role": s.Cfg.Role, "public_host": s.Cfg.Server.PublicHost}
	synced, syncOK := s.Runtime.syncSnapshot()
	out["forgejo"] = map[string]any{"last_sync": rfc(synced), "ok": syncOK}
	state, last := s.syncthing()
	out["syncthing"] = map[string]any{"state": state, "last": last}
	sats := []map[string]any{}
	devs, err := (&satellite.Server{DB: s.DB}).Devices()
	if err != nil {
		s.warn("devices", err)
	}
	for _, d := range devs {
		if d.Revoked {
			continue
		}
		var seen *string
		if d.LastSeen != nil {
			seen = rfc(*d.LastSeen)
		}
		sats = append(sats, map[string]any{"name": d.Name, "last_seen": seen})
	}
	out["satellites"] = sats
}

// syncthing reports the Syncthing connector as a folder state: its last
// test passing means the folder was idle; "failing" or "unset" otherwise.
func (s *Server) syncthing() (string, *string) {
	if s.Connectors == nil {
		return connectors.StatusUnset, nil
	}
	st, err := s.Connectors.Get("syncthing")
	if err != nil {
		return connectors.StatusFailing, nil
	}
	var last *string
	if st.CheckedAt != nil {
		last = rfc(*st.CheckedAt)
	}
	if st.Status == connectors.StatusOK {
		return "idle", last
	}
	return st.Status, last
}

// newest returns the latest mtime of the existing paths (zero when none).
func newest(paths ...string) time.Time {
	var t time.Time
	for _, p := range paths {
		if st, err := os.Stat(p); err == nil && st.ModTime().After(t) {
			t = st.ModTime()
		}
	}
	return t
}

// nextWeekly is the next occurrence of day at hh:mm (local to now) strictly
// after now. Empty values default to Sunday 21:00; invalid ones give false.
func nextWeekly(now time.Time, day, at string) (time.Time, bool) {
	if strings.TrimSpace(day) == "" {
		day = "Sunday"
	}
	if strings.TrimSpace(at) == "" {
		at = "21:00"
	}
	wd, ok := weekday(day)
	if !ok {
		return time.Time{}, false
	}
	hm, err := time.Parse("15:04", strings.TrimSpace(at))
	if err != nil {
		return time.Time{}, false
	}
	y, m, d := now.Date()
	t := time.Date(y, m, d, hm.Hour(), hm.Minute(), 0, 0, now.Location())
	t = t.AddDate(0, 0, (int(wd)-int(t.Weekday())+7)%7)
	if !t.After(now) {
		t = t.AddDate(0, 0, 7)
	}
	return t, true
}

func weekday(s string) (time.Weekday, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	for d := time.Sunday; d <= time.Saturday; d++ {
		name := strings.ToLower(d.String())
		if s == name || (len(s) >= 3 && strings.HasPrefix(name, s)) {
			return d, true
		}
	}
	return 0, false
}

// weeklyLogTail bounds how much of weekly.log is read.
const weeklyLogTail = 64 << 10

// weeklyLog reports when the weekly review last wrote its log and whether
// the last 50 lines are free of "error" and "fail" (case-insensitive).
func weeklyLog(path string) (last time.Time, ok, ran bool) {
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}, false, false
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return time.Time{}, false, false
	}
	if st.Size() > weeklyLogTail {
		if _, err := f.Seek(-weeklyLogTail, io.SeekEnd); err != nil {
			return st.ModTime(), false, true
		}
	}
	b, err := io.ReadAll(f)
	if err != nil && !errors.Is(err, io.EOF) {
		return st.ModTime(), false, true
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > 50 {
		lines = lines[len(lines)-50:]
	}
	for _, l := range lines {
		l = strings.ToLower(l)
		if strings.Contains(l, "error") || strings.Contains(l, "fail") {
			return st.ModTime(), false, true
		}
	}
	return st.ModTime(), true, true
}
