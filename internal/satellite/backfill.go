package satellite

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/projects"
	"baton/internal/state"
	"baton/internal/usage"
)

// Project classes a backfill reports its rows by.
const (
	ClassPrivate     = "private"         // not a work project: rows go up
	ClassWorkUpload  = "work-upload"     // work project with uploads on: rows go up
	ClassWorkTotals  = "work-totals"     // work project with uploads off: day totals only
	ClassNoProject   = "no-project"      // a session outside any project: rows go up
	ClassUnknown     = "unknown-project" // not registered here: skipped (it may be a work project)
	ClassServerHomed = "server-homed"    // runs only: the server keeps that history itself
	ClassLiveExport  = "live-export"     // runs only: still running or ended within 7 days; baton serve sends them
)

// Tables a backfill reads (and "totals", the day totals it builds).
const (
	TableUsage  = "usage"
	TableBrain  = "brain_events"
	TableRuns   = "runs"
	TableTotals = "totals"
)

var tableOrder = map[string]int{TableUsage: 0, TableBrain: 1, TableRuns: 2, TableTotals: 3}

// BackfillLine counts one table's rows of one project class: Rows found
// and Sent, the items queued for the server (would be, on a dry run). For
// "totals", Rows are the project-days.
type BackfillLine struct {
	Table, Class string
	Rows, Sent   int
}

// BackfillReport is what a backfill found and queued.
type BackfillReport struct {
	Lines  []BackfillLine
	Queued int // items put into the outbox (0 on a dry run)
}

// BulkSink takes outbox items in chunks (the Outbox).
type BulkSink interface {
	EnqueueAll(items []Queued) error
}

// Backfill puts the Mac's history into the outbox once: usage rows and
// brain events (the regular export starts at the end of the tables), and
// agent runs that ended before the regular export's 7-day window, with
// their summary metadata. Everything goes through
// the outbox, so Client.Push redacts it with the project's current settings
// and the server's ingest applies as for live rows; the server stores each
// row once (usage by message key, brain events by the Mac's id, runs by run
// id, totals by project and day), so a second backfill changes nothing.
//
// A work project with uploads off sends none of its rows: its past days
// go up as day totals (session cost, runs and their cost) under its
// pseudonym. Runs of server-homed projects stay on the Mac, as in the
// regular export. Rows of a project not registered here are skipped.
type Backfill struct {
	DB *state.DB
	// Cfg decides which projects are work projects (config work_profile_name and its fail-closed rule).
	Cfg config.Config
	// Sink receives the items; nil = dry run (count only).
	Sink BulkSink
	// Prices prices the work projects' day totals.
	Prices func() (usage.Prices, error)
	Now    func() time.Time
	// Since limits the history (zero = all of it).
	Since time.Time
	// Chunk is the number of items per outbox transaction; 0 = 500. The
	// push sends the outbox 200 items per request.
	Chunk int

	scopes  map[string]backfillScope
	lines   map[[2]string]*BackfillLine
	pending []Queued
	queued  int
}

type backfillScope struct {
	class, name string
	homeServer  bool
}

// Run counts the history and, unless it is a dry run, queues it.
func (b *Backfill) Run() (BackfillReport, error) {
	b.scopes = map[string]backfillScope{}
	b.lines = map[[2]string]*BackfillLine{}
	b.pending, b.queued = nil, 0
	err := errors.Join(b.usage(), b.brainEvents(), b.runs(), b.totals())
	if err == nil {
		err = b.flush()
	}
	rep := BackfillReport{Queued: b.queued}
	for _, l := range b.lines {
		rep.Lines = append(rep.Lines, *l)
	}
	sort.Slice(rep.Lines, func(i, j int) bool {
		a, c := rep.Lines[i], rep.Lines[j]
		if a.Table != c.Table {
			return tableOrder[a.Table] < tableOrder[c.Table]
		}
		return a.Class < c.Class
	})
	return rep, err
}

func (b *Backfill) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

// count records one row of table and class; send queues its item.
func (b *Backfill) count(table, class string, send bool, kind string, payload any) error {
	k := [2]string{table, class}
	l := b.lines[k]
	if l == nil {
		l = &BackfillLine{Table: table, Class: class}
		b.lines[k] = l
	}
	l.Rows++
	if !send {
		return nil
	}
	l.Sent++
	if b.Sink == nil {
		return nil
	}
	b.pending = append(b.pending, Queued{Kind: kind, Payload: payload})
	chunk := b.Chunk
	if chunk <= 0 {
		chunk = 500
	}
	if len(b.pending) >= chunk {
		return b.flush()
	}
	return nil
}

func (b *Backfill) flush() error {
	if b.Sink == nil || len(b.pending) == 0 {
		return nil
	}
	if err := b.Sink.EnqueueAll(b.pending); err != nil {
		return fmt.Errorf("backfill: %w", err)
	}
	b.queued += len(b.pending)
	b.pending = nil
	return nil
}

// scope classifies a project id (cached).
func (b *Backfill) scope(projectID string) (backfillScope, error) {
	if projectID == "" {
		return backfillScope{class: ClassNoProject}, nil
	}
	if sc, ok := b.scopes[projectID]; ok {
		return sc, nil
	}
	sc := backfillScope{class: ClassUnknown}
	p, err := projects.Get(b.DB, projectID)
	switch {
	case errors.Is(err, projects.ErrNotFound):
	case err != nil:
		return sc, fmt.Errorf("backfill: project %s: %w", projectID, err)
	default:
		h, err := GetHome(b.DB, p.ID)
		if err != nil {
			return sc, fmt.Errorf("backfill: project %s: %w", projectID, err)
		}
		sc = backfillScope{class: ClassPrivate, name: p.Name, homeServer: h.Home == HomeServer}
		if b.Cfg.IsWork(p.Profile) {
			sc.class = ClassWorkUpload
			if !h.Upload {
				sc.class = ClassWorkTotals
			}
		}
	}
	b.scopes[projectID] = sc
	return sc, nil
}

// rowsGoUp reports whether a usage row or brain event of class leaves the
// Mac as it is (the Exporter's rule).
func rowsGoUp(class string) bool {
	return class == ClassPrivate || class == ClassWorkUpload || class == ClassNoProject
}

const backfillPage = 1000

func (b *Backfill) usage() error {
	var cur int64
	for {
		rows, err := b.DB.Query(`SELECT rowid, tool, session, msg_key, project_id, model, ts, input, output, cache_write5m, cache_write1h, cache_read
			FROM usage WHERE rowid > ? AND ts >= ? ORDER BY rowid LIMIT ?`, cur, b.Since.Unix(), backfillPage)
		if err != nil {
			return fmt.Errorf("backfill usage: %w", err)
		}
		var page []UsagePayload
		for rows.Next() {
			var u UsagePayload
			if err := rows.Scan(&cur, &u.Tool, &u.Session, &u.MsgKey, &u.ProjectID, &u.Model, &u.TS,
				&u.Input, &u.Output, &u.CacheWrite5m, &u.CacheWrite1h, &u.CacheRead); err != nil {
				_ = rows.Close()
				return fmt.Errorf("backfill usage: %w", err)
			}
			page = append(page, u)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("backfill usage: %w", err)
		}
		if len(page) == 0 {
			return nil
		}
		for _, u := range page {
			sc, err := b.scope(u.ProjectID)
			if err != nil {
				return err
			}
			if err := b.count(TableUsage, sc.class, rowsGoUp(sc.class), KindUsage, u); err != nil {
				return err
			}
		}
	}
}

func (b *Backfill) brainEvents() error {
	var cur int64
	for {
		rows, err := b.DB.Query(`SELECT id, ts, tool, session, project_id, op, target FROM brain_events
			WHERE id > ? AND origin = 'session' AND ts >= ? ORDER BY id LIMIT ?`, cur, b.Since.UnixMilli(), backfillPage)
		if err != nil {
			return fmt.Errorf("backfill brain events: %w", err)
		}
		var page []BrainEventPayload
		for rows.Next() {
			var e BrainEventPayload
			if err := rows.Scan(&e.ID, &e.TS, &e.Tool, &e.Session, &e.ProjectID, &e.Op, &e.Target); err != nil {
				_ = rows.Close()
				return fmt.Errorf("backfill brain events: %w", err)
			}
			cur = e.ID
			page = append(page, e)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("backfill brain events: %w", err)
		}
		if len(page) == 0 {
			return nil
		}
		for _, e := range page {
			sc, err := b.scope(e.ProjectID)
			if err != nil {
				return err
			}
			if err := b.count(TableBrain, sc.class, rowsGoUp(sc.class), KindBrainEvent, e); err != nil {
				return err
			}
		}
	}
}

// runs queues the runs outside the regular export's window
// (liveRun) of projects whose content goes up; the Exporter sends the
// newer ones with their current state, so a run that changes state during
// the backfill never reaches the server in an older state after a newer
// one. A work project with uploads off is counted here and sent in its
// day totals.
func (b *Backfill) runs() error {
	list, err := dispatch.ListRuns(b.DB)
	if err != nil {
		return fmt.Errorf("backfill runs: %w", err)
	}
	cutoff := b.now().Add(-runKeep)
	for _, r := range list {
		if r.Started.Before(b.Since) {
			continue
		}
		sc, err := b.scope(r.ProjectID)
		if err != nil {
			return err
		}
		class, send := sc.class, false
		switch {
		case liveRun(r, cutoff):
			if sc.class != ClassWorkTotals { // uploads-off runs go up in the totals whatever their age
				class = ClassLiveExport
			}
		case sc.class == ClassUnknown || sc.class == ClassNoProject:
			class = ClassUnknown
		case sc.homeServer:
			class = ClassServerHomed
		case sc.class != ClassWorkTotals:
			send = true
		}
		if err := b.count(TableRuns, class, send, KindRun, runPayload(r, sc.name)); err != nil {
			return err
		}
	}
	return nil
}

// totals queues the past days of each work project with uploads off:
// its session cost and its runs. Today's totals go up with every push.
func (b *Backfill) totals() error {
	list, err := projects.List(b.DB, projects.Filter{})
	if err != nil {
		return fmt.Errorf("backfill totals: %w", err)
	}
	var prices usage.Prices
	today := day(b.now())
	for _, p := range list {
		sc, err := b.scope(p.ID)
		if err != nil {
			return err
		}
		if sc.class != ClassWorkTotals {
			continue
		}
		if prices == nil {
			if b.Prices == nil {
				return errors.New("backfill totals: no price table")
			}
			if prices, err = b.Prices(); err != nil {
				return fmt.Errorf("backfill totals: price table: %w", err)
			}
		}
		cost, err := usageByDay(b.DB, p.ID, b.Since, prices)
		if err != nil {
			return err
		}
		runs, err := runsByDay(b.DB, p.ID, b.Since)
		if err != nil {
			return err
		}
		days := map[string]bool{}
		for d := range cost {
			days[d] = true
		}
		for d := range runs {
			days[d] = true
		}
		sorted := make([]string, 0, len(days))
		for d := range days {
			if d < today {
				sorted = append(sorted, d)
			}
		}
		sort.Strings(sorted)
		for _, d := range sorted {
			t := TotalsPayload{ProjectID: p.ID, Project: p.Name, Day: d, USD: cost[d], Counts: map[string]int{},
				Runs: runs[d].n, RunUSD: runs[d].usd}
			if err := b.count(TableTotals, ClassWorkTotals, true, KindTotals, t); err != nil {
				return err
			}
		}
	}
	return nil
}
