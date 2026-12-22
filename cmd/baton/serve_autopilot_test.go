package main

import (
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/autopilot"
	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/state"
	"baton/internal/telegram"
)

type fakeMerges struct {
	err   error
	added []telegram.MergeEntry
}

func (f *fakeMerges) Add(_ time.Time, e telegram.MergeEntry) error {
	if f.err != nil {
		return f.err
	}
	f.added = append(f.added, e)
	return nil
}

// TestAutopilotReporterRespectsQuiet (T-66 review): a merge goes into the summary; when it cannot be
// queued it is sent alone, but not while the owner muted the chat; a run that needs him is sent unless
// muted; a Yonder project is never reported.
func TestAutopilotReporterRespectsQuiet(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := projects.Sync(db, []projects.Project{
		{ID: "p-alpha", Path: "/x/alpha", Name: "alpha", Profile: "private", Git: true},
		{ID: "p-shop", Path: "/x/shop", Name: "shop", Profile: "yonder", Git: true},
	}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.WorkProfileName, cfg.RestrictedTerms = "yonder", []string{"yonder"} // the owner's setup
	cfg.Dispatch.Notify = true
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.Local)
	m := &fakeMerges{}
	var sent []string
	r := autopilotReporter{db: db, cfg: cfg, merges: m, log: slog.New(slog.NewTextHandler(io.Discard, nil)), now: func() time.Time { return now },
		send: func(title, body string) error { sent = append(sent, body); return nil }}
	merged := autopilot.Outcome{Outcome: autopilot.OutcomeMerged, ProjectID: "p-alpha", Project: "alpha", ItemID: "T-1", Title: "A thing", ReviewID: 4, MergeCommit: "abc"}
	needs := autopilot.Outcome{Outcome: autopilot.OutcomeDenied, ProjectID: "p-alpha", Project: "alpha", ItemID: "T-2", Title: "Other"}

	r.report(merged)
	if len(m.added) != 1 || len(sent) != 0 || m.added[0].ReviewID != 4 {
		t.Fatalf("merge: queued %+v, sent %q", m.added, sent)
	}
	r.report(needs)
	if len(sent) != 1 || !strings.Contains(sent[0], "needs you") {
		t.Fatalf("needs-you: %q", sent)
	}

	// muted: neither a needs-you report nor a merge that could not be queued goes out
	if err := telegram.SetQuiet(db, now.Add(time.Hour), "test"); err != nil {
		t.Fatal(err)
	}
	m.err = errors.New("database is locked")
	r.report(merged)
	r.report(needs)
	if len(sent) != 1 {
		t.Fatalf("sent while muted: %q", sent)
	}
	// after the quiet: the merge that could not be queued is sent alone
	now = now.Add(2 * time.Hour)
	r.report(merged)
	if len(sent) != 2 || !strings.Contains(sent[1], "Autopilot merged alpha T-1") {
		t.Fatalf("fallback: %q", sent)
	}
	// Yonder: nothing at all
	m.err = nil
	r.report(autopilot.Outcome{Outcome: autopilot.OutcomeMerged, ProjectID: "p-shop", Project: "shop", ItemID: "T-1", ReviewID: 9, MergeCommit: "def"})
	r.report(autopilot.Outcome{Outcome: autopilot.OutcomeDenied, ProjectID: "p-shop", Project: "shop", ItemID: "T-3"})
	if len(m.added) != 1 || len(sent) != 2 {
		t.Fatalf("Yonder reported: queued %+v, sent %q", m.added, sent)
	}
}
