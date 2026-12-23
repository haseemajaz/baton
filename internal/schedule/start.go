package schedule

import (
	"fmt"
	"slices"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/events"
	"baton/internal/projects"
)

// Blocker says why the dispatcher would never start it on its own, or "". A start time only delays
// a start: it gives no authority a task does not have already, so such a task is refused.
func Blocker(it *backlog.Item) string {
	switch {
	case it.Kind != backlog.KindTask || it.Status != backlog.Ready:
		return it.ID + " is not a task in Ready"
	case it.Owner != backlog.OwnerAgent:
		return it.ID + " is not owned by @agent"
	}
	for _, t := range it.Tags {
		if slices.Contains([]string{"security", "prod", backlog.TagHeld}, t) || backlog.IsNeedsTag(t) {
			return it.ID + " is tagged #" + t + ", it starts only when you press Run"
		}
	}
	return ""
}

// SetStart writes when the item may start; the zero time removes the start time. The change is
// recorded as an event that names who did it. The checks see the item as it is being written, so
// nothing can change between a check and the write.
func SetStart(d actions.Deps, p projects.Project, id string, at, now time.Time, loc *time.Location, who string, checks ...func(*backlog.Item) error) (backlog.Item, error) {
	var out backlog.Item
	text := ""
	if !at.IsZero() {
		if !at.After(now) || at.Sub(now) > maxAhead {
			return out, fmt.Errorf("%w: a start time is later than now, at most a year ahead", ErrInvalid)
		}
		text = at.In(loc).Format(Layout)
	}
	err := backlog.OpenStore(p.Path).Update(func(doc *backlog.Document) error {
		it := doc.Find(id)
		if it == nil {
			return fmt.Errorf("%w: no item %s", ErrInvalid, id)
		}
		if why := Blocker(it); text != "" && why != "" {
			return fmt.Errorf("%w: %s", ErrInvalid, why)
		}
		for _, check := range checks {
			if err := check(it); err != nil {
				return err
			}
		}
		if err := doc.SetNote(id, backlog.KeyStartAt, text); err != nil {
			return err
		}
		out = *doc.Find(id)
		return nil
	})
	if err != nil {
		return out, err
	}
	what := "start time removed"
	if text != "" {
		what = "starts at " + text + " at the earliest"
	}
	_ = events.Record(d.DB, "item_scheduled", p.ID, fmt.Sprintf("%s %s: %s (by %s)", out.ID, out.Title, what, who))
	return out, nil
}
