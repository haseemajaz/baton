package backlog

import "time"

// StartLayout is the time of a Start-at note, in the spending time zone ([dispatch] time_zone).
const StartLayout = "2006-01-02 15:04"

// Note returns the text of the item's note key, or "".
func (it *Item) Note(key string) string {
	for _, n := range it.Notes {
		if n.Key == key {
			return n.Text
		}
	}
	return ""
}

// StartTime is the time of the item's Start-at note; ok is false without a readable one.
func (it *Item) StartTime(loc *time.Location) (time.Time, bool) {
	t, err := time.ParseInLocation(StartLayout, it.Note(KeyStartAt), loc)
	return t, err == nil
}

// StartsLater reports that the item must not be started on its own yet. A Start-at note Baton
// cannot read holds the item too: a mistyped time must never start it early.
func (it *Item) StartsLater(now time.Time, loc *time.Location) bool {
	if it.Note(KeyStartAt) == "" {
		return false
	}
	t, ok := it.StartTime(loc)
	return !ok || t.After(now)
}
