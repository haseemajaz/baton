package dispatch

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"baton/internal/backlog"
	"baton/internal/projects"
)

const dependsMD = `# Backlog

## Ready

- [ ] T-2 Second @agent size:s
  After T-1.
- [ ] T-3 Third @agent size:s
  Depends: T-4, T-1
- [ ] T-5 Fifth @agent size:s
  After D-7 and T-4.

## In progress

- [ ] T-1 First

## Done

- [x] T-4 Four
`

// TestDependencyHold: an item that names an unfinished task is neither picked
// automatically nor run by hand; the refusal names the dependency. Once the
// dependency is Done it runs.
func TestDependencyHold(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, dependsMD)
	got, err := Eligible(f.db, f.cfg, day)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"alpha/T-5"}; !slices.Equal(candidateIDs(got), want) {
		t.Fatalf("eligible = %v, want %v (T-2, T-3 wait for T-1)", candidateIDs(got), want)
	}
	d := f.dispatcher(commitRunner(t), true)
	_, err = d.RunNow(context.Background(), p.ID, "T-3")
	if !errors.Is(err, ErrWaiting) || !strings.Contains(err.Error(), "waits for T-1 (not Done)") || strings.Contains(err.Error(), "T-4") {
		t.Fatalf("RunNow(T-3) = %v", err)
	}
	if f.item(p, "T-3").Status != backlog.Ready {
		t.Fatal("a refused run moved the item")
	}
	if err := backlog.OpenStore(p.Path).Update(func(doc *backlog.Document) error { return doc.Move("T-1", backlog.Done) }); err != nil {
		t.Fatal(err)
	}
	if got, _ = Eligible(f.db, f.cfg, day); !slices.Equal(candidateIDs(got), []string{"alpha/T-2", "alpha/T-3", "alpha/T-5"}) {
		t.Fatalf("eligible after T-1 is Done = %v", candidateIDs(got))
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-2"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	if f.item(p, "T-2").Status != backlog.InReview {
		t.Fatalf("T-2 = %v", f.item(p, "T-2").Status)
	}
}

// TestRetryRefusedWhileWaiting: Retry of a Blocked item that waits is
// refused before anything is written (the file stays byte for byte).
func TestRetryRefusedWhileWaiting(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, dependsMD)
	if err := backlog.OpenStore(p.Path).Update(func(doc *backlog.Document) error {
		if err := doc.Move("T-2", backlog.Blocked); err != nil {
			return err
		}
		return doc.SetNote("T-2", backlog.KeyBlocked, "failed earlier")
	}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(p.Path, "BACKLOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	d := f.dispatcher(commitRunner(t), true)
	if _, err := d.Retry(context.Background(), p.ID, "T-2"); !errors.Is(err, ErrWaiting) {
		t.Fatalf("Retry = %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(p.Path, "BACKLOG.md")); !bytes.Equal(before, after) {
		t.Fatalf("a refused retry wrote BACKLOG.md:\n%s", after)
	}
	if it := f.item(p, "T-2"); it.Status != backlog.Blocked || note(it, backlog.KeyBlocked) != "failed earlier" {
		t.Fatalf("item = %v %+v", it.Status, it.Notes)
	}
}

// TestRunRefusalFlagsACycle: two items waiting for each other are refused
// with a hint that they can never run.
func TestRunRefusalFlagsACycle(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD(
		"- [ ] T-1 One @agent size:s\n  After T-2.", "- [ ] T-2 Two @agent size:s\n  After T-1.", "- [ ] T-3 Three @agent size:s\n  After T-1."))
	d := f.dispatcher(commitRunner(t), true)
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); !errors.Is(err, ErrWaiting) || !strings.Contains(err.Error(), "waits for T-2 (not Done) (possible cycle)") {
		t.Fatalf("T-1: %v", err)
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-3"); !errors.Is(err, ErrWaiting) || strings.Contains(err.Error(), "cycle") {
		t.Fatalf("T-3 only waits for a cycle: %v", err)
	}
}
