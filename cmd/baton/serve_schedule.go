package main

import (
	"log/slog"

	"baton/internal/config"
	"baton/internal/connectors"
	"baton/internal/notify"
	"baton/internal/projects"
	"baton/internal/satellite"
	"baton/internal/schedule"
	"baton/internal/spending"
)

// wireReminders adds the loop that sends the owner's due reminders (T-79). He asked for each one,
// so the notification switch and quiet hours do not hold them back; a failed send is tried again. Like
// the routines, they live on the server (or a local Baton), never on a satellite. custom says the
// sender was handed in (tests): it is used as it is.
func (s *serve) wireReminders(e *env, log *slog.Logger, sender notify.Sender, reg *connectors.Registry, custom bool) {
	if e.cfg.Role == config.RoleSatellite {
		return
	}
	m := &schedule.Messenger{DB: e.db, Send: sender.Send, Log: log, Loc: spending.Location(e.db, e.cfg),
		Hidden: reminderFilter(e)}
	var can func() bool
	switch {
	case custom:
	case e.cfg.Role == config.RoleLocal:
		// Not the desktop sender of the other messages: without a notifier a reminder is not delivered.
		m.Send, m.MaxRunes, can = notify.Send, notify.MaxRunes, notify.HasDesktop
	default:
		can = func() bool { return reg.CanNotify(e.cfg.Server.PublicHost) }
	}
	s.web.CanRemind = can
	if s.web.Ask != nil {
		s.web.Ask.CanRemind = can
	}
	s.loops = append(s.loops, m.Loop)
}

// reminderFilter keeps work projects' names out of a reminder: the server's projects and those the
// Macs report.
func reminderFilter(e *env) func(schedule.Reminder) bool {
	all := func() ([]projects.Project, error) {
		ps, err := projects.List(e.db, projects.Filter{})
		if err != nil {
			return nil, err
		}
		macs, err := satellite.MacProjects(e.db, e.cfg)
		if err != nil {
			return nil, err
		}
		for _, p := range macs {
			// One without a profile or known only as totals stays unknown, so its reminder is generic.
			if p.Profile != "" && !p.TotalsOnly {
				ps = append(ps, projects.Project{ID: p.ID, Name: p.Name, Profile: p.Profile})
			}
		}
		return ps, nil
	}
	return schedule.Hidden(e.cfg.Policy(), all, workNames(e.db, e.cfg))
}
