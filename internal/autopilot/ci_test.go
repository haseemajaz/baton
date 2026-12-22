package autopilot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
)

func TestPushTriggered(t *testing.T) {
	for _, tc := range []struct {
		name, file, body string
		want             bool
	}{
		{"push mapping", ".forgejo/workflows/d.yml", "name: d\non:\n  push:\n    branches: [main]\njobs: {}\n", true},
		{"push list", ".github/workflows/d.yml", "on: [push, pull_request]\njobs: {}\n", true},
		{"push inline map", ".github/workflows/d.yml", "on: { push: { branches: [main] } }\n", true},
		{"quoted on", ".github/workflows/d.yml", "\"on\":\n  push:\n", true},
		{"push in a list under on", ".gitea/workflows/d.yml", "on:\n  - push\n  - workflow_dispatch\n", true},
		{"pull request only", ".github/workflows/t.yml", "on:\n  pull_request:\n    branches: [main]\njobs:\n  push-images: {}\n", false},
		{"dispatch and schedule", ".forgejo/workflows/t.yml", "on:\n  workflow_dispatch:\n  schedule:\n    - cron: '0 3 * * *'\njobs: {}\n", false},
		{"no on key counts", ".github/workflows/odd.yml", "jobs: {}\n", true},
		{"gitlab always", ".gitlab-ci.yml", "stages: [deploy]\n", true},
		{"woodpecker always", ".woodpecker/build.yml", "steps: {}\n", true},
		{"comment lines inside on are skipped", ".github/workflows/t.yml", "on:\n  pull_request:\n# push to main later\n    # push: {}\n  workflow_dispatch:\njobs: {}\n", false},
		{"a comment line does not end the block", ".github/workflows/t.yml", "on:\n  pull_request:\n# a note\n  push:\n", true},
		{"trailing comment is no trigger", ".github/workflows/t.yml", "on: [pull_request] # not push\n", false},
		{"commented-out on key is not the key", ".github/workflows/t.yml", "# on: push\non: [workflow_dispatch]\n", false},
	} {
		if got := pushTriggered(tc.file, tc.body); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	for name, want := range map[string]bool{".forgejo/workflows/a.yml": true, ".github/workflows/a.yaml": true, ".gitlab-ci.yml": true, ".woodpecker.yml": true,
		".woodpecker/x.yml": true, ".drone.yml": true, "Jenkinsfile": true, ".circleci/config.yml": true, "bitbucket-pipelines.yml": true,
		".travis.yml": true, ".buildkite/pipeline.yml": true, ".buildkite/hooks/post-checkout": true, "src/Jenkinsfile": false, ".circleci/other.yml": false,
		".github/workflows/README.md": false, "docs/workflows/a.yml": false, "src/.github/workflows/a.yml": false} {
		if isCIFile(name) != want {
			t.Errorf("isCIFile(%s) = %v", name, !want)
		}
	}
}

func (f *fixture) commitFile(name, body string) {
	f.t.Helper()
	p := filepath.Join(f.proj.Path, name)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		f.t.Fatal(err)
	}
	git(f.t, f.proj.Path, "add", "-A")
	git(f.t, f.proj.Path, "commit", "-q", "-m", "add "+name)
}

// M7: a base branch with a pipeline that runs on push is a production line whatever its name: pushing
// the merge starts that pipeline, so turning auto-merge on needs the second confirmation.
func TestPushPipelineMakesTheBaseBranchAProductionLine(t *testing.T) {
	f := newFixture(t, "main", "private")
	if got := PushCI(context.Background(), f.proj.Path, "main"); len(got) != 0 {
		t.Fatalf("CI found in a repo without any: %v", got)
	}
	f.commitFile(".forgejo/workflows/deploy.yml", "on:\n  push:\n    branches: [main]\njobs: {}\n")
	f.commitFile(".forgejo/workflows/test.yml", "on:\n  pull_request:\n")
	ci := PushCI(context.Background(), f.proj.Path, "main")
	if !slices.Equal(ci, []string{".forgejo/workflows/deploy.yml"}) {
		t.Fatalf("PushCI = %v", ci)
	}
	// turning on without the confirmation is refused, with it recorded
	err := SetProject(f.db, f.proj.ID, Input{AutoMerge: true}, "alex@example.invalid", f.now, "main", true)
	if !errors.Is(err, ErrNeedsConfirmation) {
		t.Fatalf("SetProject without confirmation = %v", err)
	}
	if err := SetProject(f.db, f.proj.ID, Input{AutoMerge: true, ConfirmProduction: "main"}, "alex@example.invalid", f.now, "main", true); err != nil {
		t.Fatal(err)
	}
	p, _ := GetProject(f.db, f.proj.ID)
	if p.ProductionAck != "main" || !p.ProductionFor("main", true) || p.ProductionFor("main", false) {
		t.Fatalf("project = %+v", p)
	}
	// an explicit "no" does not hide the pipeline
	no := false
	q := Project{Production: &no}
	if !q.ProductionFor("main", true) || q.ProductionFor("main", false) {
		t.Fatal("an explicit no overrides a push pipeline")
	}
}

// M7: a pipeline that appears after auto-merge was turned on (no confirmation was needed then) stops
// the merge until the owner confirms; the reviewer is not asked meanwhile.
func TestPipelineAppearingLaterNeedsTheConfirmation(t *testing.T) {
	f := newFixture(t, "main", "private")
	f.commitFile(".github/workflows/release.yml", "on:\n  push:\n    tags: ['v*']\n    branches: [main]\n")
	id := f.run(map[string]string{"feature.go": "package a\n"})
	f.tick()
	rv := f.stays(id, OutcomeNeedsConfirm)
	if rv.Final || !strings.Contains(rv.Detail, "pipeline") || !strings.Contains(rv.Detail, ".github/workflows/release.yml") || f.rv.calls() != 0 {
		t.Fatalf("%+v calls %d", rv, f.rv.calls())
	}
	f.turnOn(Input{AutoMerge: true}) // confirms: the fixture names the base branch
	f.now = f.now.Add(time.Minute)
	f.tick()
	if f.item(id).Status != backlog.Done {
		t.Fatalf("not merged after the confirmation: %v", f.item(id).Status)
	}
}

// Presence of another CI system's file counts, and a branch that cannot be listed counts too (fail closed).
func TestOtherPipelinesAndErrorsCountAsPushPipelines(t *testing.T) {
	f := newFixture(t, "main", "private")
	ctx := context.Background()
	for _, name := range []string{".drone.yml", "Jenkinsfile", ".circleci/config.yml", "bitbucket-pipelines.yml", ".travis.yml", ".buildkite/pipeline.yml"} {
		f.commitFile(name, "x\n")
	}
	if got := PushCI(ctx, f.proj.Path, "main"); len(got) != 6 {
		t.Fatalf("PushCI = %v", got)
	}
	if got := PushCI(ctx, f.proj.Path, "no-such-branch"); len(got) != 1 || !strings.Contains(got[0], "could not be listed") {
		t.Fatalf("an unreadable branch must count as a pipeline: %v", got)
	}
	if got := PushCI(ctx, filepath.Join(f.proj.Path, "missing"), "main"); len(got) != 1 {
		t.Fatalf("an unreadable repo must count as a pipeline: %v", got)
	}
	if got := PushCI(ctx, f.proj.Path, ""); got != nil {
		t.Fatalf("no base, nothing to look at: %v", got)
	}
}

// An explicit "not production" cannot be stored over a detected pipeline without the confirmation: the
// API answers with the needs-confirmation error, not success.
func TestExplicitNoDoesNotSkipTheConfirmationForAPipeline(t *testing.T) {
	f := newFixture(t, "main", "private")
	no := false
	in := Input{AutoMerge: true, Production: &no}
	if err := SetProject(f.db, f.proj.ID, in, "alex@example.invalid", f.now, "main", true); !errors.Is(err, ErrNeedsConfirmation) {
		t.Fatalf("explicit no over a pipeline = %v", err)
	}
	in.ConfirmProduction = "main"
	if err := SetProject(f.db, f.proj.ID, in, "alex@example.invalid", f.now, "main", true); err != nil {
		t.Fatal(err)
	}
	if p, _ := GetProject(f.db, f.proj.ID); p.ProductionAck != "main" || p.ProductionAckBy == "" {
		t.Fatalf("confirmation not stored: %+v", p)
	}
	// without a pipeline the explicit no still means no confirmation on a non-default branch
	if err := SetProject(f.db, f.proj.ID, Input{AutoMerge: true, Production: &no}, "m", f.now, "release", false); err != nil {
		t.Fatalf("explicit no without a pipeline: %v", err)
	}
	yes := true
	if err := SetProject(f.db, f.proj.ID, Input{AutoMerge: true, Production: &yes}, "m", f.now, "main", false); !errors.Is(err, ErrNeedsConfirmation) {
		t.Fatalf("explicit yes = %v", err)
	}
}
