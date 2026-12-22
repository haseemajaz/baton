package autopilot

import (
	"context"
	"strings"
	"testing"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/settings"
)

// T-73: a project without auto-merge still gets the AI review (default on); an approval is recorded,
// nothing is merged and nothing goes to Telegram: the owner merges from the review queue.
func TestReviewOnlyWithoutAutoMerge(t *testing.T) {
	f := newFixture(t, "main", "private")
	_ = TurnOff(f.db, f.proj.ID)
	id := f.run(map[string]string{"feature.go": "package a\n"})
	f.tick()
	if f.rv.calls() != 1 || f.reportCount() != 0 {
		t.Fatalf("reviewer calls %d, reports %d; want 1 and 0", f.rv.calls(), f.reportCount())
	}
	if got := f.item(id).Status; got != backlog.InReview {
		t.Fatalf("item is %v, want In review", got)
	}
	rv := f.review(id)
	if rv.Outcome != OutcomeApproved || !rv.Final || rv.Merged || rv.ApprovedTip == "" || rv.ApprovedTip != rv.ReviewedTip {
		t.Fatalf("review = %+v", rv)
	}
	// a second scan pays the reviewer nothing more
	f.tick()
	if f.rv.calls() != 1 {
		t.Fatalf("reviewer called again: %d", f.rv.calls())
	}
}

// Without auto-merge the deny globs and size limits do not stop the review: the owner merges by hand,
// so the review still runs and the protected paths are named for him.
func TestReviewOnlyNamesProtectedPaths(t *testing.T) {
	f := newFixture(t, "main", "private")
	_ = TurnOff(f.db, f.proj.ID)
	id := f.run(map[string]string{"package.json": "{}\n", "feature.go": "package a\n"})
	f.tick()
	rv := f.review(id)
	if rv.Outcome != OutcomeApproved || !strings.Contains(rv.Detail, "package.json") {
		t.Fatalf("review = %+v", rv)
	}
}

func TestReviewOnlyChangesAskedAndGate(t *testing.T) {
	f := newFixture(t, "main", "private")
	_ = TurnOff(f.db, f.proj.ID)
	f.rv.text = `{"verdict":"request_changes","findings":["missing test"]}`
	id := f.run(map[string]string{"feature.go": "package a\n"})
	f.tick()
	if rv := f.review(id); rv.Outcome != OutcomeNotApproved || !rv.Final || rv.Findings[0] != "missing test" {
		t.Fatalf("review = %+v", rv)
	}
	if f.reportCount() != 0 {
		t.Fatal("a review-only outcome was reported")
	}
}

// Review-only never runs where the autopilot may not look: held agents, Yonder, the switch off.
func TestReviewOnlyRespectsHoldYonderAndSwitch(t *testing.T) {
	cases := map[string]struct {
		prof  string
		setup func(f *fixture)
	}{
		"agents held": {"private", func(f *fixture) {
			_, _ = f.db.Exec(`UPDATE project_home SET dispatch_hold = 1 WHERE project_id = ?`, f.proj.ID)
		}},
		"yonder":     {"yonder", func(*fixture) {}},
		"switch off": {"private", func(f *fixture) { _ = settings.Set(f.db, settings.KeyAutopilotReviewAll, "false") }},
		"stopped":    {"private", func(f *fixture) { _ = Stop(f.db, "alex", false) }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "main", tc.prof)
			_ = TurnOff(f.db, f.proj.ID)
			id := f.run(map[string]string{"feature.go": "package a\n"})
			tc.setup(f)
			f.tick()
			if f.rv.calls() != 0 {
				t.Fatalf("reviewer called %d times", f.rv.calls())
			}
			r, _ := dispatch.GetRun(f.db, f.proj.ID, id)
			if _, ok := GetReview(f.db, r.ID); ok {
				t.Fatal("a review was recorded")
			}
		})
	}
}

// An approval given while auto-merge was off lands once the owner turns auto-merge on, without
// paying the reviewer again.
func TestApprovedReviewOnlyMergesWhenAutoMergeIsTurnedOn(t *testing.T) {
	f := newFixture(t, "main", "private")
	_ = TurnOff(f.db, f.proj.ID)
	id := f.run(map[string]string{"feature.go": "package a\n"})
	f.tick()
	f.turnOn(Input{AutoMerge: true})
	f.tick()
	if got := f.item(id).Status; got != backlog.Done {
		t.Fatalf("item is %v, want Done", got)
	}
	if f.rv.calls() != 1 {
		t.Fatalf("reviewer calls = %d, want 1", f.rv.calls())
	}
}

// A review-only approval of a run that touches a protected path, or of a #security task, does not
// become an auto-merge when auto-merge is turned on: the autopilot's own rules still refuse it.
func TestReviewOnlyApprovalIsNoPassForAutoMerge(t *testing.T) {
	cases := map[string]struct {
		files   map[string]string
		tags    []string
		outcome string
	}{
		"package.json": {map[string]string{"package.json": "{}\n", "feature.go": "package a\n"}, nil, OutcomeDenied},
		"#security":    {map[string]string{"feature.go": "package a\n"}, []string{"security"}, OutcomeRisky},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "main", "private")
			_ = TurnOff(f.db, f.proj.ID)
			id := f.run(tc.files, tc.tags...)
			f.tick()
			if rv := f.review(id); rv.Outcome != OutcomeApproved {
				t.Fatalf("review-only = %+v", rv)
			}
			f.turnOn(Input{AutoMerge: true})
			f.tick()
			if got := f.item(id).Status; got != backlog.InReview {
				t.Fatalf("item is %v: auto-merged", got)
			}
			if rv := f.review(id); rv.Merged || rv.Outcome != tc.outcome {
				t.Fatalf("after auto-merge on: %+v, want %s", rv, tc.outcome)
			}
		})
	}
}

// NeedsEye reads the diff: a protected path is named, an ordinary change is not, a missing commit errs.
func TestNeedsEye(t *testing.T) {
	f := newFixture(t, "main", "private")
	_ = TurnOff(f.db, f.proj.ID)
	check := func(id string) (string, error) {
		r := mustRun(t, f, id)
		tip := git(t, f.proj.Path, "rev-parse", "refs/heads/"+r.Branch)
		return NeedsEye(context.Background(), f.proj.Path, r, tip, Project{ProjectID: f.proj.ID})
	}
	plain := f.run(map[string]string{"feature.go": "package a\n"})
	if why, err := check(plain); err != nil || why != "" {
		t.Fatalf("plain: %q %v", why, err)
	}
	pkg := f.run(map[string]string{"package.json": "{}\n"})
	if why, err := check(pkg); err != nil || !strings.Contains(why, "package.json") {
		t.Fatalf("package.json: %q %v", why, err)
	}
	if _, err := NeedsEye(context.Background(), f.proj.Path, mustRun(t, f, plain), "", Project{}); err == nil {
		t.Fatal("no commit gave no error")
	}
}
