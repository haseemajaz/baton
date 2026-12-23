package schedule

import (
	"errors"
	"testing"

	"baton/internal/projects"
	"baton/internal/restrict"
)

func TestHidden(t *testing.T) {
	policy := restrict.New("acme", true, []string{"acme"})
	all := func() ([]projects.Project, error) {
		return []projects.Project{{ID: "w", Name: "shopfront", Profile: "acme"}, {ID: "p", Name: "garage", Profile: "private"}}, nil
	}
	work := func() ([]string, error) { return []string{"Účetní Portál"}, nil } // a Mac's work project
	hidden := Hidden(policy, all, work)
	for _, c := range []struct {
		r    Reminder
		want bool
	}{
		{Reminder{Text: "water the plants"}, false},
		{Reminder{Text: "check garage", Project: "p"}, false},
		{Reminder{Text: "call ACME"}, true},
		{Reminder{Text: "deploy Shopfront"}, true},
		{Reminder{Text: "deploy", Project: "w"}, true},
		{Reminder{Text: "deploy", Project: "gone"}, true},
		{Reminder{Text: "restart ucetni portal"}, true},
		{Reminder{Text: "restart ÚČETNÍ portál"}, true},
	} {
		if got := hidden(c.r); got != c.want {
			t.Errorf("Hidden(%+v) = %v", c.r, got)
		}
	}
	broken := Hidden(policy, all, func() ([]string, error) { return nil, errors.New("no names") })
	if !broken(Reminder{Text: "water the plants"}) {
		t.Error("unreadable work names must hide the text")
	}
}
