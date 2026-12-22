package satellite

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/state"
	"baton/internal/usage"
)

// runPayload is what of a run leaves the Mac: its summary metadata, never
// the diff, the worktree, the agent session or the gate output (Redact
// still checks the reason and summary at send time).
func runPayload(r dispatch.Run, project string) RunPayload {
	rp := RunPayload{ProjectID: r.ProjectID, Project: project, ItemID: r.ItemID, RunID: r.ID, Tool: r.Tool, Model: r.Model,
		Size: r.Size, Branch: r.Branch, Gates: dispatch.GateOutcome(r), State: r.State, Reason: r.Reason, Summary: r.Summary,
		Started: r.Started.Unix(), USD: r.USD, RetryOf: r.RetryOf, Cause: r.Cause, Provider: r.Profile}
	if !r.Ended.IsZero() {
		rp.Ended = r.Ended.Unix()
	}
	return rp
}

// liveRun reports whether the regular export still sends r: it runs, waits for review (however long
// ago it ended), or ended or changed its state after cutoff. Runs in review are few (max_unreviewed holds a
// project back), and the Exporter sends a run again only when its payload changed.
func liveRun(r dispatch.Run, cutoff time.Time) bool {
	return r.Ended.IsZero() || r.State == dispatch.StateReview || !r.Ended.Before(cutoff) || !r.StateAt.Before(cutoff)
}

// dayRuns counts a project's runs (any state) and their cost per local day
// they started, from since on.
type dayRuns struct {
	n   int
	usd float64
}

func runsByDay(db *state.DB, projectID string, since time.Time) (map[string]dayRuns, error) {
	rows, err := db.Query(`SELECT started, usd FROM runs WHERE project_id = ? AND started >= ?`, projectID, since.Unix())
	if err != nil {
		return nil, fmt.Errorf("runs by day: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]dayRuns{}
	for rows.Next() {
		var started int64
		var usd float64
		if err := rows.Scan(&started, &usd); err != nil {
			return nil, fmt.Errorf("runs by day: %w", err)
		}
		d := day(time.Unix(started, 0))
		r := out[d]
		r.n++
		r.usd += usd
		out[d] = r
	}
	return out, rows.Err()
}

// usageByDay prices a project's usage rows per local day, from since on.
func usageByDay(db *state.DB, projectID string, since time.Time, prices usage.Prices) (map[string]float64, error) {
	rows, err := db.Query(`SELECT date(ts, 'unixepoch', 'localtime'), model, sum(input), sum(output), sum(cache_write5m), sum(cache_write1h), sum(cache_read)
		FROM usage WHERE project_id = ? AND ts >= ? GROUP BY 1, 2`, projectID, since.Unix())
	if err != nil {
		return nil, fmt.Errorf("usage by day: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]float64{}
	for rows.Next() {
		var d string
		var r usage.Record
		if err := rows.Scan(&d, &r.Model, &r.Input, &r.Output, &r.CacheWrite5m, &r.CacheWrite1h, &r.CacheRead); err != nil {
			return nil, fmt.Errorf("usage by day: %w", err)
		}
		usd, _ := usage.Cost(r, prices) // an unpriced model counts 0, as in the cost view
		out[d] += usd
	}
	return out, rows.Err()
}

// MacRun is a satellite's agent run as the server shows it.
type MacRun struct {
	Device string // the paired device's name
	RunPayload
}

// MacRuns lists the runs satellites reported that started at or after
// since, newest first. ProjectID is the server's id of a project the device
// moved to the server, "" for any other (Project keeps the name).
func MacRuns(db *state.DB, cfg config.Config, since time.Time) ([]MacRun, error) {
	var out []MacRun
	err := satStateRows(db, cfg, KindRun, func(device, payload, serverID string) {
		var m MacRun
		if json.Unmarshal([]byte(payload), &m.RunPayload) != nil || m.Started < since.Unix() {
			return
		}
		m.Device, m.ProjectID = device, serverID
		out = append(out, m)
	})
	if err != nil {
		return nil, fmt.Errorf("satellite runs: %w", err)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Started > out[j].Started })
	return out, nil
}

// MacTotal is a day's totals of a satellite's project that sends totals
// only (a work project with uploads off, under its pseudonym).
type MacTotal struct {
	Device string
	TotalsPayload
}

// MacTotals lists the day totals satellites reported for since's day and
// later, newest day first.
func MacTotals(db *state.DB, cfg config.Config, since time.Time) ([]MacTotal, error) {
	from := day(since)
	var out []MacTotal
	err := satStateRows(db, cfg, KindTotals, func(device, payload, _ string) {
		var m MacTotal
		if json.Unmarshal([]byte(payload), &m.TotalsPayload) != nil || m.Day < from {
			return
		}
		m.Device = device
		out = append(out, m)
	})
	if err != nil {
		return nil, fmt.Errorf("satellite totals: %w", err)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Day != out[j].Day {
			return out[i].Day > out[j].Day
		}
		return out[i].Project < out[j].Project
	})
	return out, nil
}

// satStateRows calls fn with each sat_state payload of kind: the device's
// name, the payload, and the server's id of its project when the device
// moved that project to the server.
//
// Only rows the server may show pass: those of a project the device moved
// to the server, totals under a pseudonym, and rows of a project whose own
// project row is there and is not a work project (profile work) with
// uploads off. Rows
// an older Mac build left behind (it never withdrew) stay hidden.
func satStateRows(db *state.DB, cfg config.Config, kind string, fn func(device, payload, serverID string)) error {
	work := cfg.WorkProfile()
	// The projects whose own row says they are not a work project with uploads off (by this machine's
	// policy, or because the satellite said "work" itself): their rows may show.
	prows, err := db.Query(`SELECT device, COALESCE(json_extract(payload, '$.project_id'), ''),
		COALESCE(json_extract(payload, '$.profile'), ''), COALESCE(json_extract(payload, '$.upload'), 0),
		COALESCE(json_extract(payload, '$.work'), 0) FROM sat_state WHERE kind = ?`, KindProject)
	if err != nil {
		return err
	}
	shownProject := map[string]bool{}
	for prows.Next() {
		var device, pid, profile string
		var upload, said bool
		if err := prows.Scan(&device, &pid, &profile, &upload, &said); err != nil {
			_ = prows.Close()
			return err
		}
		if upload || (!said && !cfg.IsWork(profile)) {
			shownProject[device+"\x00"+pid] = true
		}
	}
	if err := errors.Join(prows.Err(), prows.Close()); err != nil {
		return err
	}
	rows, err := db.Query(`SELECT s.device, COALESCE(d.name, s.device), s.payload,
		COALESCE(json_extract(s.payload, '$.project_id'), ''),
		COALESCE((SELECT pk.project_id FROM project_keys pk WHERE pk.device = s.device AND pk.project_id != ''
				AND pk.local_id = json_extract(s.payload, '$.project_id') LIMIT 1), '')
		FROM sat_state s LEFT JOIN devices d ON d.id = s.device
		WHERE s.kind = ?`, kind)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var deviceID, device, payload, local, serverID string
		if err := rows.Scan(&deviceID, &device, &payload, &local, &serverID); err != nil {
			return err
		}
		shown := shownProject[deviceID+"\x00"+local]
		if serverID == "" && !isPseudonym(work, local) && !shown {
			continue
		}
		fn(device, payload, serverID)
	}
	return rows.Err()
}
