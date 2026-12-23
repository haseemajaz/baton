package routines

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/gitenv"
	"baton/internal/projects"
	"baton/internal/satellite"
)

// The weekly "Unused projects" check asks the owner about projects nobody touched for a long time. It
// runs no model, and it only files a decision: nothing is paused, archived or merged by it.

const (
	KindUnused = "unused"
	// BuiltinUnused is the Builtin value of the weekly check.
	BuiltinUnused = "unused"
	// TagUnused marks the decisions it files.
	TagUnused = "still-needed"

	unusedTitle = "Is this project still needed?"
	// unusedAfter is how long a project rests before it is asked about, unusedAgain how long an asked
	// project is left alone, unusedPerRun how many projects one run asks about.
	unusedAfter  = 60 * 24 * time.Hour
	unusedAgain  = 180 * 24 * time.Hour
	unusedPerRun = 3
	gitTimeout   = 20 * time.Second
)

// SeedUnused creates the weekly check when it is missing. It starts paused: a routine works only once
// the owner turns it on in the browser.
func (s *Service) SeedUnused() error {
	var n int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM routines WHERE builtin = ?`, BuiltinUnused).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	now := s.now()
	_, err := insertRoutine(s.DB, Routine{Name: "Unused projects", Builtin: BuiltinUnused, Kind: KindUnused,
		Schedule: Schedule{Kind: Weekly, Weekday: int(time.Sunday), Time: "18:00"}, Size: defaultSize, MaxSize: defaultSize,
		Paused: true, Created: now, Updated: now, CreatedBy: "baton"})
	return err
}

type unusedProject struct {
	p     projects.Project
	last  time.Time
	open  int
	spent float64
}

// lastWork is the newest commit of the checked-out branch that is not Baton's own backlog bookkeeping,
// or the newest merge, run, session, comment, answered decision or adoption when that is later (the kinds
// are the stored ones, not the UI's names). Zero = not known.
func (s *Service) lastWork(ctx context.Context, p projects.Project) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", p.Path, "log", "-1", "--format=%ct", "--invert-grep", "--grep=^backlog: ")
	cmd.Env = gitenv.Environ()
	out, err := cmd.Output()
	if err != nil {
		return time.Time{}, fmt.Errorf("git log: %w", err)
	}
	var last int64
	if t := strings.TrimSpace(string(out)); t != "" {
		if last, err = strconv.ParseInt(t, 10, 64); err != nil {
			return time.Time{}, fmt.Errorf("git log: %w", err)
		}
	}
	var ev int64
	if err := s.DB.QueryRow(`SELECT COALESCE(MAX(ts), 0) FROM events WHERE project_id = ?
		AND kind IN ('merged', 'item_comment', 'decision', 'session', 'run_started', 'home_adopt')`, p.ID).Scan(&ev); err != nil {
		return time.Time{}, err
	}
	if last = max(last, ev); last == 0 {
		return time.Time{}, nil
	}
	return time.Unix(last, 0), nil
}

// findUnused lists the projects to ask about, longest untouched first. Work projects are left out, and so
// is every project not homed on the server (a Mac's own projects are not in this registry at all); problems name projects that could not be read.
func (s *Service) findUnused(ctx context.Context, now time.Time) (found []unusedProject, problems int, err error) {
	tracked := projects.TrackTracked
	ps, err := projects.List(s.DB, projects.Filter{Track: &tracked})
	if err != nil {
		return nil, 0, err
	}
	pol := s.Cfg.Policy()
	for _, p := range ps {
		if !p.Git || pol.Hidden(p.Profile, p.Name) {
			continue
		}
		h, err := satellite.GetHome(s.DB, p.ID)
		if err != nil {
			return nil, 0, err
		}
		if h.Home != satellite.HomeServer {
			continue
		}
		var asked int
		if err := s.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE project_id = ? AND kind = 'item_added' AND ts > ? AND text LIKE ?`,
			p.ID, now.Add(-unusedAgain).Unix(), "D-% "+unusedTitle).Scan(&asked); err != nil {
			return nil, 0, err
		}
		if asked > 0 {
			continue
		}
		doc, err := backlog.OpenStore(p.Path).Load()
		if err != nil {
			problems++
			continue
		}
		u := unusedProject{p: p}
		open := false
		for _, it := range doc.Items() {
			if it.Status == backlog.Done {
				continue
			}
			u.open++
			open = open || (it.Kind == backlog.KindDecision && it.Title == unusedTitle)
		}
		if open {
			continue
		}
		if u.last, err = s.lastWork(ctx, p); err != nil {
			problems++
			continue
		}
		if u.last.IsZero() || now.Sub(u.last) < unusedAfter {
			continue
		}
		if err := s.DB.QueryRow(`SELECT COALESCE(SUM(usd), 0) FROM runs WHERE project_id = ? AND started > ?`,
			p.ID, now.Add(-30*24*time.Hour).Unix()).Scan(&u.spent); err != nil {
			return nil, 0, err
		}
		found = append(found, u)
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].last.Before(found[j].last) })
	return found, problems, nil
}

func (s *Service) runUnused(ctx context.Context) Run {
	now := s.now()
	found, problems, err := s.findUnused(ctx, now)
	if err != nil {
		return Run{State: RunFailed, Reason: oneLine("unused projects: "+err.Error(), maxReason)}
	}
	var lines []string
	var errs []error
	for _, u := range found {
		if len(lines) == unusedPerRun {
			break
		}
		rec := "Pause: stop its agents and keep the repository."
		if u.spent == 0 && u.open == 0 {
			rec = "Archive: nothing is open and no agent works on it."
		}
		it, err := actions.Add(s.Actions, u.p, backlog.Item{Kind: backlog.KindDecision, Title: unusedTitle,
			Status: backlog.NeedsDecision, Owner: s.Cfg.Owner(), Tags: []string{TagUnused, backlog.TagNeedsOwner}, Notes: []backlog.Note{
				{Key: backlog.KeyContext, Text: fmt.Sprintf("Last work %s (%d days ago). %d open item(s). Agents cost $%.2f in the last 30 days.",
					u.last.In(s.loc()).Format("2006-01-02"), int(now.Sub(u.last).Hours()/24), u.open, u.spent)},
				{Key: backlog.KeyOptions, Text: "(a) Keep and work on it (b) Pause: hold its agents (c) Merge into another project, name it (d) Archive"},
				{Key: backlog.KeyRecommendation, Text: rec + " Your answer changes nothing by itself."},
			}})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", u.p.Name, err))
			continue
		}
		lines = append(lines, u.p.Name+" "+it.ID)
	}
	problems += len(errs)
	if err := errors.Join(errs...); err != nil && len(lines) == 0 {
		return Run{State: RunFailed, Reason: oneLine("unused projects: "+err.Error(), maxReason)}
	}
	res := "No unused project to ask about."
	if len(lines) > 0 {
		res = "Still needed? " + strings.Join(lines, ", ")
		if n := len(found) - len(lines) - len(errs); n > 0 {
			res += fmt.Sprintf(" (%d more next time)", n)
		}
	}
	if problems > 0 {
		res += fmt.Sprintf(" %d project(s) could not be read or asked about.", problems)
	}
	return Run{State: RunDone, Filed: strings.Join(lines, "\n"), Result: res}
}
