package actions

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/projects"
	"baton/internal/state"
)

func setup(t *testing.T) (Deps, projects.Project) {
	t.Helper()
	dir := t.TempDir()
	db, err := state.Open(filepath.Join(dir, "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	return Deps{DB: db, Now: func() time.Time { return day }}, projects.Project{ID: "p1", Name: "repo", Path: repo}
}

func TestAddMoveDecide(t *testing.T) {
	d, p := setup(t)
	var hooked string
	d.OnDecide = func(_ projects.Project, it backlog.Item, a string) error { hooked = it.ID + "=" + a; return nil }
	tk, err := Add(d, p, backlog.Item{Title: "Write tests", Status: backlog.Ready, Priority: 2})
	if err != nil || tk.ID != "T-1" {
		t.Fatalf("add: %v %+v", err, tk)
	}
	dc, err := Add(d, p, backlog.Item{Kind: backlog.KindDecision, Title: "Pick DB", Status: backlog.NeedsDecision})
	if err != nil || dc.ID != "D-1" {
		t.Fatalf("add decision: %v %+v", err, dc)
	}
	if _, err := Move(d, p, "T-1", backlog.Done, "Evidence: make check green", true); err != nil {
		t.Fatal(err)
	}
	if _, err := Move(d, p, "D-1", backlog.Done, "", true); !errors.Is(err, ErrAgentCannotDecide) {
		t.Fatalf("agent closed a decision: %v", err)
	}
	if _, err := Decide(d, p, "D-1", "SQLite"); err != nil {
		t.Fatal(err)
	}
	if hooked != "D-1=SQLite" {
		t.Fatalf("hook = %q", hooked)
	}
	b, _ := os.ReadFile(filepath.Join(p.Path, "BACKLOG.md"))
	s := string(b)
	for _, want := range []string{"- [x] T-1 Write tests p2  Evidence: make check green", "D-1 Pick DB  Decision: SQLite (2026-12-18)"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in\n%s", want, s)
		}
	}
	refs, errs := List([]projects.Project{p}, backlog.Done)
	if len(errs) > 0 || len(refs) != 2 {
		t.Fatalf("list done = %d %v", len(refs), errs)
	}
}

func TestMoveBadNote(t *testing.T) {
	d, p := setup(t)
	if _, err := Add(d, p, backlog.Item{Title: "x", Status: backlog.Ready}); err != nil {
		t.Fatal(err)
	}
	if _, err := Move(d, p, "T-1", backlog.InProgress, "Whatever: x", false); err == nil {
		t.Fatal("expected note key error")
	}
}

func TestStatusFromWord(t *testing.T) {
	for w, want := range map[string]backlog.Status{"doing": backlog.InProgress, "review": backlog.InReview, "Done": backlog.Done, "In progress": backlog.InProgress} {
		if got, err := StatusFromWord(w); err != nil || got != want {
			t.Errorf("%s -> %v %v", w, got, err)
		}
	}
	if _, err := StatusFromWord("nope"); err == nil {
		t.Error("expected error")
	}
}

func TestDecideBeforeHook(t *testing.T) {
	tests := []struct {
		name      string
		hookErr   error
		wantOpen  bool
		wantAfter bool
	}{
		{"hook ok writes the decision", nil, false, true},
		{"hook error leaves it open", errors.New("apply failed"), true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, p := setup(t)
			if _, err := Add(d, p, backlog.Item{Kind: backlog.KindDecision, Title: "Pick DB", Status: backlog.NeedsDecision}); err != nil {
				t.Fatal(err)
			}
			var seenStatus backlog.Status
			var after bool
			d.BeforeDecide = func(p projects.Project, it backlog.Item, a string) error {
				doc, err := backlog.OpenStore(p.Path).Load()
				if err != nil {
					return err
				}
				seenStatus = doc.Find(it.ID).Status
				return tc.hookErr
			}
			d.OnDecide = func(projects.Project, backlog.Item, string) error { after = true; return nil }
			it, err := Decide(d, p, "D-1", "(a) SQLite")
			if (err != nil) != (tc.hookErr != nil) {
				t.Fatalf("err = %v", err)
			}
			if tc.hookErr != nil && (!errors.Is(err, ErrNotDecided) || !errors.Is(err, tc.hookErr) || it.ID != "") {
				t.Fatalf("err = %v, item %+v", err, it)
			}
			if seenStatus != backlog.NeedsDecision {
				t.Errorf("hook saw status %v, want it before the write", seenStatus)
			}
			doc, _ := backlog.OpenStore(p.Path).Load()
			if open := doc.Find("D-1").Status == backlog.NeedsDecision; open != tc.wantOpen {
				t.Errorf("open = %v", open)
			}
			if after != tc.wantAfter {
				t.Errorf("OnDecide ran = %v", after)
			}
		})
	}
}
