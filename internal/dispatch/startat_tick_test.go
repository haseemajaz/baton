package dispatch

import (
	"context"
	"slices"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/projects"
	"baton/internal/spending"
)

func TestScheduledItemWaitsForItsStartTime(t *testing.T) {
	f := newFixture(t)
	f.cfg.Dispatch.Concurrency = 5
	later := day.In(spending.Location(f.db, f.cfg)).Add(3 * time.Hour).Format(backlog.StartLayout)
	p := f.repo("alpha", projects.TrackTracked, backlogMD(
		"- [ ] T-1 Tonight @agent size:s\n  Start-at: "+later,
		"- [ ] T-2 Ordinary @agent size:s",
		"- [ ] T-3 Also later @agent size:s\n  Start-at: "+later,
	))
	for at, want := range map[time.Time][]string{day: {"alpha/T-2"}, day.Add(4 * time.Hour): {"alpha/T-1", "alpha/T-3", "alpha/T-2"}} {
		got, err := Eligible(f.db, f.cfg, at)
		if err != nil || !slices.Equal(candidateIDs(got), want) {
			t.Fatalf("eligible at %s = %v %v, want %v", at, candidateIDs(got), err, want)
		}
	}
	d := f.dispatcher(&fakeRunner{}, true)
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatalf("Run before the start time: %v", err)
	}
	d.Wait()
	// The run used the start time up: it must not hold back a send-back or a retry.
	if it := f.item(p, "T-1"); it.Note(backlog.KeyStartAt) != "" {
		t.Fatalf("start time left on a started item: %+v", it.Notes)
	}
}
