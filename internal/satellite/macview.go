package satellite

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/state"
)

// Mac-homed projects as the server shows them (server role): what each
// satellite sent into sat_state, under the id "<device>.<local id>". A
// project the device moved to the server is left out (the server has it),
// and so is anything of a revoked device.

// ErrNoMacProject is returned for an id that names no satellite project.
var ErrNoMacProject = errors.New("no such project on a satellite")

var deviceIDRe = regexp.MustCompile(`^d-[0-9a-f]{8}$`)

// MacProjectID is the server's id of a satellite's project.
func MacProjectID(device, localID string) string { return device + "." + localID }

// ParseMacProjectID splits a MacProjectID; ok is false for anything else
// (server project ids contain no dot after a device id).
func ParseMacProjectID(id string) (device, localID string, ok bool) {
	device, localID, ok = strings.Cut(id, ".")
	// A pseudonym (<work>-<n>) matches localIDRe too.
	if !ok || !deviceIDRe.MatchString(device) || !localIDRe.MatchString(localID) {
		return "", "", false
	}
	return device, localID, true
}

// MacProject is one satellite project with what the satellite sent about it.
type MacProject struct {
	ID, Device, DeviceName, LocalID string
	Name, Profile                   string
	Upload                          bool
	// SaysWork: the satellite itself called the project a work project (its policy may know more than
	// this machine's).
	SaysWork bool
	// TotalsOnly is a work project with uploads off: only its name
	// (a pseudonym), item counts and cost are known.
	TotalsOnly bool
	Items      []ItemPayload
	Runs       []RunPayload
	Gate       *GatePayload
	// Totals is the newest day's totals (work projects only).
	Totals *TotalsPayload
	// Updated is the newest report about the project.
	Updated time.Time
	// LastSeen is the device's last contact (zero = never).
	LastSeen time.Time
	// reported: the device sent the project itself (not only items or runs).
	reported bool
}

// Key is the project's command key (project_keys.key).
func (p MacProject) Key() string { return p.Device + "/" + p.LocalID }

// Item returns the item with id (nil when the Mac did not send it).
func (p MacProject) Item(id string) *ItemPayload {
	for i := range p.Items {
		if p.Items[i].ID == id {
			return &p.Items[i]
		}
	}
	return nil
}

// Run returns the newest run of an item (nil when none).
func (p MacProject) Run(itemID string) *RunPayload {
	var best *RunPayload
	for i := range p.Runs {
		r := &p.Runs[i]
		if r.ItemID == itemID && (best == nil || r.Started > best.Started) {
			best = r
		}
	}
	return best
}

// MacProjects lists the satellites' projects, by device name then name.
//
// work is the work profile name (config work_profile_name, the same as the
// satellite's): its projects are listed only when uploads are on, and a
// pseudonym <work>-<n> only as totals.
func MacProjects(db *state.DB, cfg config.Config) ([]MacProject, error) {
	work := cfg.WorkProfile()
	rows, err := db.Query(`SELECT s.device, COALESCE(d.name, s.device), COALESCE(d.last_seen, 0), s.kind, s.payload, s.updated
		FROM sat_state s JOIN devices d ON d.id = s.device
		WHERE COALESCE(d.revoked, 0) = 0 AND s.kind IN (?, ?, ?, ?, ?)`, KindProject, KindItem, KindRun, KindGate, KindTotals)
	if err != nil {
		return nil, fmt.Errorf("satellite projects: %w", err)
	}
	defer func() { _ = rows.Close() }()
	byID := map[string]*MacProject{}
	get := func(device, name string, seen int64, local string) *MacProject {
		id := MacProjectID(device, local)
		p := byID[id]
		if p == nil {
			p = &MacProject{ID: id, Device: device, DeviceName: name, LocalID: local, Name: local}
			if seen > 0 {
				p.LastSeen = time.Unix(seen, 0)
			}
			byID[id] = p
		}
		return p
	}
	for rows.Next() {
		var device, name, kind, payload string
		var seen, updated int64
		if err := rows.Scan(&device, &name, &seen, &kind, &payload, &updated); err != nil {
			return nil, fmt.Errorf("satellite projects: %w", err)
		}
		local := payloadProject(json.RawMessage(payload))
		if local == "" || !localIDRe.MatchString(local) {
			continue
		}
		p := get(device, name, seen, local)
		if u := time.Unix(updated, 0); u.After(p.Updated) {
			p.Updated = u
		}
		addPayload(p, work, kind, []byte(payload))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("satellite projects: %w", err)
	}
	moved, err := movedKeys(db)
	if err != nil {
		return nil, err
	}
	out := make([]MacProject, 0, len(byID))
	for _, p := range byID {
		if moved[p.Key()] {
			continue
		}
		// Second guard behind the Mac's withdraw: a real project is listed only
		// with its own project row, and never a work one with uploads off
		// (its titles must not show even if rows were left behind).
		pseudo := isPseudonym(work, p.LocalID)
		if p.reported && p.SaysWork && !cfg.IsWork(p.Profile) {
			// The Mac's own policy calls it work although this server's does not know the profile name:
			// one normalisation here, so every consumer of Profile gets the same answer.
			p.Profile = work
		}
		if !pseudo && (!p.reported || ((p.SaysWork || cfg.IsWork(p.Profile)) && !p.Upload)) {
			continue
		}
		if pseudo {
			p.TotalsOnly, p.Profile, p.Name = true, work, p.LocalID
			p.Items, p.Runs, p.Gate = nil, nil, nil // nothing else may exist for a pseudonym
		}
		sort.Slice(p.Items, func(i, j int) bool { return itemNum(p.Items[i].ID) < itemNum(p.Items[j].ID) })
		sort.Slice(p.Runs, func(i, j int) bool { return p.Runs[i].Started > p.Runs[j].Started })
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].DeviceName != out[j].DeviceName {
			return out[i].DeviceName < out[j].DeviceName
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

func addPayload(p *MacProject, work, kind string, b []byte) {
	switch kind {
	case KindProject:
		var v ProjectPayload
		if json.Unmarshal(b, &v) == nil {
			if v.Name != "" {
				p.Name = v.Name
			}
			p.Profile, p.Upload, p.SaysWork, p.reported = v.Profile, v.Upload, v.Work, true
		}
	case KindItem:
		var v ItemPayload
		if json.Unmarshal(b, &v) == nil && v.ID != "" {
			p.Items = append(p.Items, v)
		}
	case KindRun:
		var v RunPayload
		if json.Unmarshal(b, &v) == nil && v.RunID != "" {
			p.Runs = append(p.Runs, v)
		}
	case KindGate:
		var v GatePayload
		if json.Unmarshal(b, &v) == nil {
			p.Gate = &v
		}
	case KindTotals:
		var v TotalsPayload
		if json.Unmarshal(b, &v) == nil && (p.Totals == nil || v.Day > p.Totals.Day) {
			p.Totals = &v
			// A pseudonym project keeps its pseudonym as name whatever a row says.
			if v.Project != "" && p.Name == p.LocalID && !isPseudonym(work, p.LocalID) {
				p.Name = v.Project
			}
		}
	}
}

// movedKeys are the device projects bound to a server project (moved).
func movedKeys(db *state.DB) (map[string]bool, error) {
	rows, err := db.Query(`SELECT key FROM project_keys WHERE project_id != ''`)
	if err != nil {
		return nil, fmt.Errorf("satellite projects: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}

// itemNum orders T-2 before T-10 (decisions after tasks of the same number).
func itemNum(id string) string {
	prefix, num, ok := strings.Cut(id, "-")
	if !ok {
		return id
	}
	return fmt.Sprintf("%s%08s", prefix, num)
}

// GetMacProject returns one satellite project by its MacProjectID.
func GetMacProject(db *state.DB, cfg config.Config, id string) (MacProject, error) {
	if _, _, ok := ParseMacProjectID(id); !ok {
		return MacProject{}, ErrNoMacProject
	}
	list, err := MacProjects(db, cfg)
	if err != nil {
		return MacProject{}, err
	}
	for _, p := range list {
		if p.ID == id {
			return p, nil
		}
	}
	return MacProject{}, ErrNoMacProject
}

// Command states as the server shows them.
const (
	CommandQueued  = "queued"
	CommandApplied = "applied"
	CommandFailed  = "failed"
)

// CommandState is a command the owner queued for a satellite and how it went.
type CommandState struct {
	ID, Device, ProjectKey, Kind string
	Payload                      CommandPayload
	State, Result                string
	Created, Acked               time.Time
	// Handed is when the poll first gave the command to its device (zero = not yet).
	Handed time.Time
}

// commandState derives the state from the Mac's ack: no ack yet is
// queued; a result the Mac marks as error, refusal, expiry or interruption
// failed; anything else applied.
func commandState(acked int64, result string) string {
	switch {
	case acked == 0:
		return CommandQueued
	case strings.HasPrefix(result, "error"), strings.HasPrefix(result, "refused"), strings.HasPrefix(result, "expired"),
		strings.HasPrefix(result, "interrupted"):
		return CommandFailed
	}
	return CommandApplied
}

// Commands lists the newest commands for a project key (all of a device's
// with key "<device>/*"), newest first, at most limit.
func Commands(db *state.DB, device, projectKey string, limit int) ([]CommandState, error) {
	q := `SELECT id, device, project_key, kind, payload, created, COALESCE(acked, 0), COALESCE(result, ''), COALESCE(handed, 0) FROM sat_commands WHERE device = ?`
	args := []any{device}
	if projectKey != "" {
		q += ` AND project_key = ?`
		args = append(args, projectKey)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("commands: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []CommandState
	for rows.Next() {
		var c CommandState
		var payload string
		var created, acked, handed int64
		if err := rows.Scan(&c.ID, &c.Device, &c.ProjectKey, &c.Kind, &payload, &created, &acked, &c.Result, &handed); err != nil {
			return nil, fmt.Errorf("commands: %w", err)
		}
		_ = json.Unmarshal([]byte(payload), &c.Payload) // a malformed payload only loses the item
		c.Created, c.State = time.Unix(created, 0), commandState(acked, c.Result)
		if handed > 0 {
			c.Handed = time.Unix(handed, 0)
		}
		if acked > 0 {
			c.Acked = time.Unix(acked, 0)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetCommand returns one command by id.
func GetCommand(db *state.DB, id string) (CommandState, error) {
	var c CommandState
	var payload string
	var created, acked, handed int64
	err := db.QueryRow(`SELECT id, device, project_key, kind, payload, created, COALESCE(acked, 0), COALESCE(result, ''), COALESCE(handed, 0) FROM sat_commands WHERE id = ?`, id).
		Scan(&c.ID, &c.Device, &c.ProjectKey, &c.Kind, &payload, &created, &acked, &c.Result, &handed)
	if errors.Is(err, sql.ErrNoRows) {
		return c, fmt.Errorf("command %s: not found", id)
	}
	if err != nil {
		return c, fmt.Errorf("command %s: %w", id, err)
	}
	_ = json.Unmarshal([]byte(payload), &c.Payload)
	c.Created, c.State = time.Unix(created, 0), commandState(acked, c.Result)
	if acked > 0 {
		c.Acked = time.Unix(acked, 0)
	}
	if handed > 0 {
		c.Handed = time.Unix(handed, 0)
	}
	return c, nil
}

// OnlineWindow is how recently a satellite must have been seen to count as
// online (it pushes and polls every 15 s).
const OnlineWindow = 2 * time.Minute

// DeviceOnline reports whether a device was seen within window of now.
func DeviceOnline(lastSeen, now time.Time, window time.Duration) bool {
	return !lastSeen.IsZero() && now.Sub(lastSeen) <= window
}

// QueueCommand creates a command like Server.CreateCommand, unless the
// newest pending command (not acked, not expired for its kind) for the same target (the
// device, project key and item) is identical in kind and payload: then it
// returns that one, so a double click does not apply an action twice.
// Only the newest counts: after pause, resume, a new pause is queued, so
// the Mac ends in the owner's last choice. reused tells which happened.
func (s *Server) QueueCommand(device, projectKey, kind string, payload any) (id string, reused bool, err error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return "", false, fmt.Errorf("command payload: %w", err)
	}
	var target struct {
		Item string `json:"item"`
	}
	_ = json.Unmarshal(b, &target)
	var lastKind, lastPayload string
	err = s.DB.QueryRow(`SELECT id, kind, payload FROM sat_commands WHERE device = ? AND project_key = ?
		AND COALESCE(json_extract(payload, '$.item'), '') = ?
		AND COALESCE(acked, 0) = 0 AND created > ? ORDER BY created DESC, rowid DESC LIMIT 1`,
		device, projectKey, target.Item, s.now().Add(-ttlOf(kind)).Unix()).Scan(&id, &lastKind, &lastPayload)
	switch {
	case err == nil && lastKind == kind && lastPayload == string(b):
		return id, true, nil
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return "", false, fmt.Errorf("command: %w", err)
	}
	id, err = s.CreateCommand(device, projectKey, kind, payload)
	return id, false, err
}
