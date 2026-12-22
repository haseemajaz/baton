package autopilot

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"baton/internal/state"
)

func openDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestProjectDefaultsAndRoundTrip(t *testing.T) {
	db := openDB(t)
	p, err := GetProject(db, "p1")
	if err != nil || p.AutoMerge || AutoMergeOn(db, "p1") {
		t.Fatalf("a project without a row has auto-merge off: %+v %v", p, err)
	}
	globs, lines, files, dailyCap := p.Effective()
	if !slices.Equal(globs, DefaultDenyGlobs) || lines != DefaultMaxDiffLines || files != DefaultMaxFiles || dailyCap != DefaultDailyCap {
		t.Fatalf("defaults: %v %d %d %d", globs, lines, files, dailyCap)
	}
	now := time.Unix(1_800_000_000, 0)
	in := Input{AutoMerge: true, DenyGlobs: []string{" docs/** ", "docs/**", "", "*.sql"}, MaxDiffLines: 100, MaxFiles: 5, DailyCap: 2}
	if err := SetProject(db, "p1", in, "alex@example.invalid", now, "main", false); err != nil {
		t.Fatal(err)
	}
	p, _ = GetProject(db, "p1")
	globs, lines, files, dailyCap = p.Effective()
	if !p.AutoMerge || !AutoMergeOn(db, "p1") || !slices.Equal(globs, append(slices.Clone(DefaultDenyGlobs), "docs/**", "*.sql")) && slices.Equal(p.DenyGlobs, []string{"docs/**", "*.sql"}) || lines != 100 || files != 5 || dailyCap != 2 ||
		p.EnabledBy != "alex@example.invalid" || !p.EnabledAt.Equal(now) {
		t.Fatalf("project = %+v", p)
	}
	if err := TurnOff(db, "p1"); err != nil {
		t.Fatal(err)
	}
	p, _ = GetProject(db, "p1")
	if p.AutoMerge || p.MaxDiffLines != 100 {
		t.Fatalf("turning off keeps the limits and flips the switch: %+v", p)
	}
	all, err := ListProjects(db)
	if err != nil || len(all) != 1 {
		t.Fatalf("list = %v %v", all, err)
	}
}

func TestInputValidation(t *testing.T) {
	long := make([]byte, 200)
	for i := range long {
		long[i] = 'a'
	}
	bad := []Input{
		{MaxDiffLines: -1}, {MaxDiffLines: MaxDiffLinesLimit + 1}, {MaxFiles: MaxFilesLimit + 1}, {DailyCap: MaxDailyCapLimit + 1},
		{DenyGlobs: []string{string(long)}}, {DenyGlobs: []string{"a\nb"}},
	}
	for i, in := range bad {
		in.Normalize()
		if err := in.Validate(); err == nil {
			t.Errorf("input %d accepted: %+v", i, in)
		}
	}
	db := openDB(t)
	if err := SetProject(db, "p", Input{MaxFiles: -3}, "m", time.Now(), "main", false); err == nil {
		t.Fatal("SetProject stored an invalid input")
	}
}

func TestReviewsAndTheDailyCount(t *testing.T) {
	db := openDB(t)
	day := time.Unix(1_800_000_000, 0)
	for i, r := range []Review{
		{RunID: "r-1", ProjectID: "p", ItemID: "T-1", Outcome: OutcomeMerged, Final: true, Merged: true, At: day},
		{RunID: "r-2", ProjectID: "p", ItemID: "T-2", Outcome: OutcomeNotApproved, Final: true, Findings: []string{"race"}, At: day.Add(time.Minute)},
		{RunID: "r-3", ProjectID: "p", ItemID: "T-3", Outcome: OutcomeMerged, Final: true, Merged: true, At: day.Add(-48 * time.Hour)},
		{RunID: "r-4", ProjectID: "other", ItemID: "T-1", Outcome: OutcomeMerged, Final: true, Merged: true, At: day},
	} {
		if err := saveReview(db, r); err != nil {
			t.Fatalf("save %d: %v", i, err)
		}
	}
	if n := MergedSince(db, "p", day.Add(-time.Hour)); n != 1 {
		t.Fatalf("merged today = %d, want 1 (an older merge and another project do not count)", n)
	}
	got, ok := LatestReview(db, "p", "T-2")
	if !ok || got.Outcome != OutcomeNotApproved || len(got.Findings) != 1 || got.Findings[0] != "race" || got.Final != true {
		t.Fatalf("latest = %+v %v", got, ok)
	}
	// saving again replaces (a capped run is judged again)
	if err := saveReview(db, Review{RunID: "r-2", ProjectID: "p", ItemID: "T-2", Outcome: OutcomeCapped, At: day}); err != nil {
		t.Fatal(err)
	}
	if got, _ := GetReview(db, "r-2"); got.Outcome != OutcomeCapped || got.Final {
		t.Fatalf("replaced = %+v", got)
	}
	recent, err := RecentReviews(db, "p", 2)
	if err != nil || len(recent) != 2 {
		t.Fatalf("recent = %v %v", recent, err)
	}
}
