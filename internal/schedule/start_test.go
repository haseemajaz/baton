package schedule

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/events"
	"baton/internal/projects"
)

func TestSetStart(t *testing.T) {
	db := openDB(t)
	dir := t.TempDir()
	board := "# Backlog\n\n## Ready\n- [ ] T-1 plain @agent\n- [ ] T-2 risky #security @agent\n- [ ] T-3 mine\n\n## Blocked\n- [ ] T-4 stuck @agent\n"
	if err := os.WriteFile(filepath.Join(dir, "BACKLOG.md"), []byte(board), 0o600); err != nil {
		t.Fatal(err)
	}
	d := actions.Deps{DB: db}
	p := projects.Project{ID: "p1", Name: "demo", Path: dir}
	at := now.Add(6 * time.Hour)
	it, err := SetStart(d, p, "T-1", at, now, prague, "owner@example.com")
	if err != nil || it.Note("Start-at") != "2026-12-23 02:00" {
		t.Fatalf("SetStart = %+v, %v", it, err)
	}
	for _, id := range []string{"T-2", "T-3", "T-4", "T-9"} {
		if _, err := SetStart(d, p, id, at, now, prague, "owner@example.com"); !errors.Is(err, ErrInvalid) {
			t.Errorf("SetStart(%s) = %v, want a refusal", id, err)
		}
	}
	if _, err := SetStart(d, p, "T-1", now.Add(-time.Minute), now, prague, "owner@example.com"); !errors.Is(err, ErrInvalid) {
		t.Errorf("past time = %v", err)
	}
	evs, err := events.List(db, time.Time{}, 1)
	if err != nil || len(evs) != 1 || !strings.Contains(evs[0].Text, "owner@example.com") {
		t.Fatalf("events = %+v, %v; want who scheduled", evs, err)
	}
	no := func(it *backlog.Item) error { return fmt.Errorf("%w: not %s", ErrInvalid, it.Note("Start-at")) }
	if _, err := SetStart(d, p, "T-1", at.Add(time.Hour), now, prague, "x", no); err == nil || !strings.Contains(err.Error(), "2026-12-23 02:00") {
		t.Errorf("a check sees the item being written and stops the write: %v", err)
	}
	it, err = SetStart(d, p, "T-1", time.Time{}, now, prague, "owner@example.com")
	if err != nil || it.Note("Start-at") != "" {
		t.Fatalf("clear = %+v, %v", it, err)
	}
}
