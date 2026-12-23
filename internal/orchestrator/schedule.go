package orchestrator

import (
	"errors"
	"slices"
	"strings"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/schedule"
	"baton/internal/spending"
)

// command answers "run T-5 at 02:00" and "remind me Friday ..." (T-79) without a model: nothing is
// started, a task only gets a start time or the owner a message later. cat holds only what the
// channel may name, so a hidden project and a nonexistent one get the same answer.
func (s *Service) command(ch Channel, c schedule.Command, cat *Catalogue, fixed *Entry, lang Lang) string {
	loc := spending.Location(s.DB, s.Cfg)
	now := s.now()
	var at time.Time
	if c.When != "" {
		var err error
		if at, err = schedule.ParseWhen(c.When, now, loc); err != nil {
			return why(err)
		}
	}
	var found []projects.Project
	if c.Item != "" {
		found = s.holding(c.Item, cat, fixed)
	}
	if c.Verb == schedule.VerbRemind {
		if s.Cfg.Role == config.RoleSatellite {
			return lang.Tr("Set reminders on the server: a satellite does not send them.", "Připomínky nastav na serveru: satelit je neposílá.")
		}
		if c.When == "" {
			return lang.Tr("When? Write one clear time first, for example: remind me Friday at 14:00 to renew the certificate.",
				"Kdy? Napiš na začátek jeden jasný čas, například: připomeň mi v pátek ve 14 obnovit certifikát.")
		}
		r := schedule.Reminder{Text: c.Text, Due: at, By: ch.Name}
		if r.Text == "" {
			r.Text = lang.Tr("reminder", "připomínka")
		}
		if s.CanRemind != nil && !s.CanRemind() {
			return why(schedule.ErrNoChannel)
		}
		if len(found) == 1 {
			r.Project, r.Item = found[0].ID, c.Item
		} else if fixed != nil {
			r.Project = fixed.ID
		}
		if _, err := schedule.Add(s.DB, r, now); err != nil {
			return why(err)
		}
		return lang.Tr("I will remind you on ", "Připomenu ti ") + at.Format(schedule.Layout) + ": " + r.Text
	}
	switch len(found) {
	case 0:
		return lang.Tr("I see no open task "+c.Item+" I can schedule from here.", "Nevidím otevřený úkol "+c.Item+", který bych odsud naplánoval.")
	case 1:
	default:
		var names []string
		for _, p := range found {
			names = append(names, p.Name)
		}
		return lang.Tr("Which project? "+c.Item+" is in "+strings.Join(names, ", ")+". Write \"project: run "+c.Item+" at 02:00\".",
			"Který projekt? "+c.Item+" je v "+strings.Join(names, ", ")+". Napiš \"projekt: spusť "+c.Item+" ve 02:00\".")
	}
	p := found[0]
	// From the phone a start time only moves later: bringing it forward is the browser's.
	var checks []func(*backlog.Item) error
	later := errors.New("a later start time is set")
	if ch.Short {
		checks = append(checks, func(it *backlog.Item) error {
			if it.StartsLater(at, loc) {
				return later
			}
			return nil
		})
	}
	if _, err := schedule.SetStart(s.Actions, p, c.Item, at, now, loc, ch.Name, checks...); errors.Is(err, later) {
		return lang.Tr(c.Item+" already has a later start time; change it in the browser.",
			c.Item+" už má pozdější čas startu; změň ho v prohlížeči.")
	} else if err != nil {
		return why(err)
	}
	return lang.Tr(c.Item+" in "+p.Name+" will start at "+at.Format(schedule.Layout)+" at the earliest, when the dispatcher and the project's agents allow it.",
		c.Item+" v "+p.Name+" se spustí nejdřív "+at.Format(schedule.Layout)+", pokud to dispatcher a agenti projektu dovolí.")
}

// why is the text of a refusal without the error's class.
func why(err error) string {
	if errors.Is(err, schedule.ErrInvalid) {
		return strings.TrimPrefix(err.Error(), schedule.ErrInvalid.Error()+": ")
	}
	return "Baton could not save that."
}

// holding lists the server's own projects of cat (or only fixed) with an open item id.
func (s *Service) holding(id string, cat *Catalogue, fixed *Entry) []projects.Project {
	var ids []string
	if fixed != nil {
		ids = []string{fixed.ID}
	} else {
		for _, o := range cat.Options() {
			ids = append(ids, o.ID)
		}
	}
	slices.Sort(ids)
	var out []projects.Project
	for _, pid := range slices.Compact(ids) {
		if e, ok := cat.Get(pid); !ok || e.Mac {
			continue // a Mac's backlog is not written from here
		}
		p, err := projects.Get(s.DB, pid)
		if err != nil {
			continue
		}
		doc, err := backlog.OpenStore(p.Path).Load()
		if err != nil {
			continue
		}
		if it := doc.Find(id); it != nil && it.Status != backlog.Done {
			out = append(out, p)
		}
	}
	return out
}
