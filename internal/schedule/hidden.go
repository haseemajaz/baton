package schedule

import (
	"slices"

	"baton/internal/projects"
	"baton/internal/restrict"
)

// Hidden says which reminders must not leave Baton in their own words (Text is the message as it
// would go out): those about, or naming, a work project or a restricted term. all are the projects
// Baton knows with their profiles, work the work projects' names (the Macs' included). When either
// cannot be read, or the reminder's project is unknown, it answers yes.
func Hidden(policy restrict.Policy, all func() ([]projects.Project, error), work func() ([]string, error)) func(Reminder) bool {
	return func(r Reminder) bool {
		if policy.Mentions(r.Text) {
			return true
		}
		ps, err := all()
		if err != nil {
			return true
		}
		names, err := work()
		if err != nil {
			return true
		}
		for _, p := range ps {
			if policy.Hidden(p.Profile, p.Name) {
				if p.ID == r.Project {
					return true
				}
				names = append(names, p.Name)
			}
		}
		// Matched as restricted terms are, so another spelling of the accents does not get through.
		if restrict.New("", true, names).Mentions(r.Text) {
			return true
		}
		return r.Project != "" && !slices.ContainsFunc(ps, func(p projects.Project) bool { return p.ID == r.Project })
	}
}
