package backlog

import (
	"testing"
	"time"
)

func TestStartsLater(t *testing.T) {
	now := time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		note         string
		later, sched bool
	}{
		{"", false, false},
		{"2026-12-23 02:00", true, true},
		{"2026-12-22 19:00", false, true},
		{"tonight", true, true}, // unreadable: hold the item rather than start it early
	} {
		d, _ := Parse([]byte("# Backlog\n\n## Ready\n- [ ] T-1 x @agent\n"))
		if c.note != "" {
			if err := d.SetNote("T-1", KeyStartAt, c.note); err != nil {
				t.Fatal(err)
			}
		}
		d, _ = Parse(d.Bytes())
		it := d.Find("T-1")
		if got := it.StartsLater(now, time.UTC); got != c.later {
			t.Errorf("StartsLater(%q) = %v", c.note, got)
		}
		if got := it.Note(KeyStartAt) != ""; got != c.sched {
			t.Errorf("Note(%q) present = %v", c.note, got)
		}
	}
}
