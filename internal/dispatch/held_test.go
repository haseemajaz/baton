package dispatch

import (
	"context"
	"slices"
	"testing"

	"baton/internal/backlog"
	"baton/internal/projects"
)

// TestHeldItemsAreNotDispatched: a task tagged #held (filed from Telegram) is not eligible and Tick
// never starts it, while the owner's Run (RunNow) still does.
func TestHeldItemsAreNotDispatched(t *testing.T) {
	f := newFixture(t)
	f.cfg.Dispatch.Concurrency = 5
	p := f.repo("alpha", projects.TrackTracked, backlogMD(
		"- [ ] T-1 From Telegram #held @agent size:s",
		"- [ ] T-2 Ordinary @agent size:s",
	))
	got, err := Eligible(f.db, f.cfg, day)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"alpha/T-2"}; !slices.Equal(candidateIDs(got), want) {
		t.Fatalf("eligible = %v, want %v", candidateIDs(got), want)
	}
	d := f.dispatcher(&fakeRunner{}, true)
	started, err := d.Tick(context.Background())
	if err != nil || len(started) != 1 || started[0].ItemID != "T-2" {
		t.Fatalf("Tick started %+v %v, want only T-2", started, err)
	}
	d.Wait()
	if got := f.item(p, "T-1").Status.Title(); got != "Ready" {
		t.Fatalf("held item moved to %s", got)
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatalf("Alex's Run on a held item: %v", err)
	}
	d.Wait()
	// Run lifts the hold: the tag does not linger on the item.
	if it := f.item(p, "T-1"); slices.Contains(it.Tags, backlog.TagHeld) {
		t.Fatalf("T-1 still held after Run: %+v", it.Tags)
	}
}

// TestNeedsTasksAreNotDispatched: a Ready task that carries any needs-* tag (needs-alex, needs-owner,
// needs-review ...) waits for a person, so the dispatcher never starts it on its own, in line with the
// review queue; the owner's Run still does.
func TestNeedsTasksAreNotDispatched(t *testing.T) {
	f := newFixture(t)
	f.cfg.Dispatch.Concurrency = 5
	p := f.repo("alpha", projects.TrackTracked, backlogMD(
		"- [ ] T-1 Needs a call #needs-alex @agent size:s",
		"- [ ] T-2 Needs a credential #needs-owner @agent size:s",
		"- [ ] T-3 Needs the vendor #NEEDS-vendor @agent size:s",
		"- [ ] T-4 Ordinary @agent size:s",
	))
	got, err := Eligible(f.db, f.cfg, day)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"alpha/T-4"}; !slices.Equal(candidateIDs(got), want) {
		t.Fatalf("eligible = %v, want %v", candidateIDs(got), want)
	}
	d := f.dispatcher(&fakeRunner{}, true)
	started, err := d.Tick(context.Background())
	if err != nil || len(started) != 1 || started[0].ItemID != "T-4" {
		t.Fatalf("Tick started %+v %v, want only T-4", started, err)
	}
	d.Wait()
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatalf("the owner's Run on a needs-* task: %v", err)
	}
	d.Wait()
}
