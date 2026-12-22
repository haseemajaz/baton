package retro

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/config"
)

// addKitProposal adds a D- item whose diff lives in the repo's kit/proposals.
func (f *fixture) addKitProposal(title, diff string) string {
	f.t.Helper()
	n := f.loadBacklog().NextNum(backlog.KindDecision)
	rel := "kit/proposals/D-" + strconv.Itoa(n) + ".diff"
	writeFile(f.t, filepath.Join(f.repo, filepath.FromSlash(rel)), diff)
	it, err := actions.Add(f.d.actions(), BatonProject(f.d), backlog.Item{Kind: backlog.KindDecision, Status: backlog.NeedsDecision,
		Title: title, Notes: []backlog.Note{{Key: backlog.KeyDiff, Text: rel}}})
	if err != nil {
		f.t.Fatal(err)
	}
	return it.ID
}

func (f *fixture) open(id string) bool {
	f.t.Helper()
	return f.loadBacklog().Find(id).Status == backlog.NeedsDecision
}

func TestResolveSymlinkOutsideRepo(t *testing.T) {
	f := newFixture(t)
	outside := filepath.Join(f.home, "outside")
	writeFile(t, filepath.Join(outside, "draft.md"), "# New\n")
	if err := os.Symlink(outside, filepath.Join(f.repo, ".codegraph")); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(f.home, "work", "AGENTS.md")
	writeFile(t, target, "# Old\n")
	tests := []struct{ name, diff, wantErr string }{
		{"create through symlink", "--- /dev/null\n+++ .codegraph/x.md\n@@ -0,0 +1 @@\n+x\n", "outside the kit"},
		{"replace source through symlink", "--- " + target + "\n+++ .codegraph/draft.md\n@@ -1 +1 @@\n-# Old\n+# New\n", "not supported"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fps, err := ParseDiff(tc.diff)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := resolve(f.d.Cfg, fps[0]); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestReplaceModeChecksHunks(t *testing.T) {
	tests := []struct {
		name    string
		inRepo  bool
		draft   string
		wantErr string
	}{
		{"outside, hunks match draft", false, "# New\n\nshort rules\n", ""},
		{"outside, draft differs from hunks", false, "# New\n\nrm -rf everything\n", "do not produce"},
		{"repo, hunks match draft", true, "# Workflow\n\n- one\n- two, shorter\n- three\n", ""},
		{"repo, draft differs from hunks", true, "# Workflow\n\nsomething else\n", "do not produce"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			var target, old, diff string
			if tc.inRepo {
				target, old = filepath.Join(f.repo, "kit", "workflow.md"), workflow
				diff = "--- kit/workflow.md\n+++ kit/proposals/draft.md\n@@ -3,3 +3,3 @@\n - one\n-- two\n+- two, shorter\n - three\n"
			} else {
				target, old = filepath.Join(f.home, "work", "AGENTS.md"), "# Old\n\nlong rules\n"
				writeFile(t, target, old)
				diff = "--- " + target + "\n+++ kit/proposals/draft.md\n@@ -1,3 +1,3 @@\n-# Old\n+# New\n \n-long rules\n+short rules\n"
			}
			writeFile(t, filepath.Join(f.repo, "kit", "proposals", "draft.md"), tc.draft)
			run(t, f.repo, "add", ".")
			run(t, f.repo, "commit", "-q", "-m", "draft")
			id := f.addProposal("replace", diff, "cost_week")
			err := f.decide(id, "(a) apply")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if readFile(t, target) != old || !f.open(id) || len(f.applies()) != 0 {
					t.Fatal("refused apply changed something")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, target); got != tc.draft {
				t.Fatalf("target = %q", got)
			}
			if tc.inRepo {
				if st := run(t, f.repo, "status", "--porcelain", "--", "kit"); strings.TrimSpace(st) != "" {
					t.Errorf("repo not clean after apply: %s", st)
				}
			}
		})
	}
}

// TestSeededD1ReproducesDraft only reads: the hunks of a seeded
// kit/proposals/D-1.diff (an installation's own, absent in a fresh clone),
// applied in a scratch repo to the AGENTS.md its header names, must give the
// draft it names byte for byte. The root is the directory of that target.
func TestSeededD1ReproducesDraft(t *testing.T) {
	cfg := config.Default()
	cfg.BatonRepo, _ = filepath.Abs(filepath.Join("..", ".."))
	b, err := os.ReadFile(filepath.Join(cfg.BatonRepo, "kit", "proposals", "D-1.diff"))
	if err != nil {
		t.Skipf("no D-1.diff: %v", err)
	}
	fps, err := ParseDiff(string(b))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Roots = []config.Root{{Path: filepath.Dir(config.Expand(fps[0].Old)), Profile: "work"}}
	tg, err := resolve(cfg, fps[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tg.Path); err != nil {
		t.Skipf("no target: %v", err)
	}
	if cur, err := os.ReadFile(tg.Path); err == nil {
		if src, err := os.ReadFile(tg.Source); err == nil && bytes.Equal(cur, src) {
			t.Skip("D-1 already applied: target equals the draft")
		}
	}
	got, err := patchCopy(context.Background(), Deps{}, tg)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(tg.Source)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("D-1 hunks give %d bytes, draft has %d", len(got), len(want))
	}
}

func TestDiffPath(t *testing.T) {
	home := t.TempDir()
	cfg := config.Config{BatonRepo: filepath.Join(home, "baton"), DataDir: filepath.Join(home, "data")}
	writeFile(t, filepath.Join(cfg.BatonRepo, "kit", "proposals", "D-1.diff"), "x")
	writeFile(t, filepath.Join(cfg.DataDir, "proposals", "D-2.diff"), "x")
	writeFile(t, filepath.Join(home, "secret"), "x")
	if err := os.Symlink(filepath.Join(home, "secret"), filepath.Join(cfg.DataDir, "proposals", "link.diff")); err != nil {
		t.Fatal(err)
	}
	tests := []struct{ note, want string }{
		{"kit/proposals/D-1.diff", filepath.Join(cfg.BatonRepo, "kit", "proposals", "D-1.diff")},
		{" proposals/D-2.diff ", filepath.Join(cfg.DataDir, "proposals", "D-2.diff")},
		{"/etc/passwd", ""},
		{filepath.Join(cfg.DataDir, "proposals", "D-2.diff"), ""},
		{"proposals/../state.sqlite", ""},
		{"kit/proposals/../../go.mod", ""},
		{"kit/workflow.md", ""},
		{"retro/2026-12-20.md", ""},
		{"~/x.diff", ""},
		{"proposals/link.diff", ""},
		{"", ""},
	}
	for _, tc := range tests {
		got, err := DiffPath(cfg, tc.note)
		if tc.want == "" {
			if err == nil {
				t.Errorf("DiffPath(%q) = %q, want error", tc.note, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("DiffPath(%q) = %q, %v; want %q", tc.note, got, err, tc.want)
		}
	}
}

func TestDecideRefusesUnreadableDiff(t *testing.T) {
	tests := []struct{ name, note string }{
		{"absolute path", "/etc/hosts"},
		{"dot dot", "proposals/../x.diff"},
		{"missing file", "proposals/D-77.diff"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			it, err := actions.Add(f.d.actions(), BatonProject(f.d), backlog.Item{Kind: backlog.KindDecision, Status: backlog.NeedsDecision,
				Title: "x", Notes: []backlog.Note{{Key: backlog.KeyDiff, Text: tc.note}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.decide(it.ID, "(a) apply"); err == nil {
				t.Fatal("decided with an unreadable diff")
			}
			if !f.open(it.ID) || len(f.applies()) != 0 {
				t.Fatal("decision written or applied")
			}
		})
	}
}

func TestDecideHookBindsDiffHash(t *testing.T) {
	f := newFixture(t)
	id := f.addKitProposal("Shorten", kitDiff)
	run(t, f.repo, "add", ".")
	run(t, f.repo, "commit", "-q", "-m", "proposal")
	ad := actions.Deps{DB: f.d.DB, Now: f.d.Now, BeforeDecide: DecideHook(f.d, strings.Repeat("0", 64))}
	if _, err := actions.Decide(ad, BatonProject(f.d), id, "(a) apply"); !errors.Is(err, ErrDiffChanged) {
		t.Fatalf("err = %v, want ErrDiffChanged", err)
	}
	if !f.open(id) || len(f.applies()) != 0 {
		t.Fatal("stale hash applied")
	}
	ad.BeforeDecide = DecideHook(f.d, hashBytes([]byte(kitDiff)))
	if _, err := actions.Decide(ad, BatonProject(f.d), id, "(a) apply"); err != nil {
		t.Fatal(err)
	}
	if f.open(id) || len(f.applies()) != 1 {
		t.Fatal("matching hash not applied")
	}
}

func TestApplyCommitFailureRollsBack(t *testing.T) {
	f := newFixture(t)
	hook := filepath.Join(f.home, "nohooks", "pre-commit")
	writeFile(t, hook, "#!/bin/sh\necho no >&2\nexit 1\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	diff := kitDiff + "--- /dev/null\n+++ b/kit/new.md\n@@ -0,0 +1 @@\n+new\n"
	id := f.addProposal("x", diff, "cost_week")
	if err := f.decide(id, "(a) apply"); err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("err = %v", err)
	}
	if st := run(t, f.repo, "status", "--porcelain", "--", "kit"); strings.TrimSpace(st) != "" {
		t.Fatalf("tree not clean after failed commit:\n%s", st)
	}
	if readFile(t, filepath.Join(f.repo, "kit", "workflow.md")) != workflow || !f.open(id) || len(f.applies()) != 0 {
		t.Fatal("failed commit left changes")
	}
}

func TestApplyRequiresRetroBranch(t *testing.T) {
	tests := []struct {
		name, branch, cfg string
		wantErr           bool
	}{
		{"main by default", "main", "", false},
		{"other branch refused", "feature", "", true},
		{"configured branch", "stage1", "stage1", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.branch != "main" {
				run(t, f.repo, "checkout", "-q", "-b", tc.branch)
			}
			if tc.cfg != "" {
				f.d.Cfg.RetroBranch = tc.cfg
			}
			id := f.addProposal("x", kitDiff, "cost_week")
			err := f.decide(id, "(a) apply")
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "retro_branch") {
					t.Fatalf("err = %v", err)
				}
				if readFile(t, filepath.Join(f.repo, "kit", "workflow.md")) != workflow || !f.open(id) {
					t.Fatal("applied on the wrong branch")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestApplyLocked(t *testing.T) {
	f := newFixture(t)
	id := f.addProposal("x", kitDiff, "cost_week")
	unlock, err := lockApply(f.d.Cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(context.Background(), f.d, id); !errors.Is(err, ErrApplyBusy) {
		t.Fatalf("err = %v, want ErrApplyBusy", err)
	}
	unlock()
	if _, err := Apply(context.Background(), f.d, id); err != nil {
		t.Fatal(err)
	}
}
