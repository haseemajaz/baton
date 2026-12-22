package gitsync

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/backlog"
)

// A base branch that vanished from Forgejo is never recreated by Baton: the sync pauses the project with the
// reason, tells the owner once, and a Merge's push is refused too. Restoring the branch resumes the sync.
func TestBaseBranchGoneFromForgejoIsNeverRecreated(t *testing.T) {
	for _, c := range []struct {
		name  string
		owner string // forgejo_repo owner of the project
		left  []string
	}{
		{"a repo Baton made, another branch left", "baton", []string{"feature"}},
		{"an adopted repo, another branch left", "home", []string{"feature"}},
		{"an adopted repo with no branch left at all", "home", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, nil)
			e.s.Cfg.Server.ForgejoOwner = "baton"
			if _, err := e.db.Exec(`UPDATE project_home SET forgejo_repo = ? WHERE project_id = ?`, c.owner+"/alpha", e.p.ID); err != nil {
				t.Fatal(err)
			}
			var alerts []string
			e.s.Alert = func(title, body string) { alerts = append(alerts, title+": "+body) }
			// Forgejo loses main; other branches may stay.
			for _, b := range c.left {
				git(t, e.bare, "branch", b, "main")
			}
			git(t, e.bare, "update-ref", "-d", "refs/heads/main")
			before := git(t, e.bare, "for-each-ref", "--format=%(refname) %(objectname)")

			for i := 0; i < 2; i++ { // the second round must not alert again
				st, err := e.s.Sync(e.ctx, e.p)
				if !errors.Is(err, ErrBaseGone) || !errors.Is(err, ErrPaused) || !st.Paused || !strings.Contains(st.Reason, "base branch main") || !strings.Contains(st.Reason, "never recreates") {
					t.Fatalf("round %d: Sync = %+v %v, want a pause for the missing base branch", i, st, err)
				}
			}
			if got := git(t, e.bare, "for-each-ref", "--format=%(refname) %(objectname)"); got != before {
				t.Fatalf("Forgejo changed: %q -> %q", before, got)
			}
			if st, _ := LoadState(e.db, e.p.ID); !st.Paused || !strings.Contains(st.Reason, "not on Forgejo") {
				t.Fatalf("stored state = %+v, want paused with the reason", st)
			}
			if len(alerts) != 1 || !strings.Contains(alerts[0], "alpha") {
				t.Fatalf("alerts = %v, want exactly one", alerts)
			}
			if !contains(e.eventKinds(), "sync_paused") {
				t.Fatalf("no sync_paused event: %v", e.eventKinds())
			}
			// Merge's push is refused as well, with the same reason.
			if err := e.s.PushMain(e.ctx, e.p); !errors.Is(err, ErrBaseGone) {
				t.Fatalf("PushMain = %v, want ErrBaseGone", err)
			}
			if got := git(t, e.bare, "for-each-ref", "--format=%(refname) %(objectname)"); got != before {
				t.Fatalf("PushMain changed Forgejo: %q", got)
			}
			// the owner restores the branch in Forgejo: the sync resumes by itself.
			git(t, e.bare, "update-ref", "refs/heads/main", git(t, e.p.Path, "rev-parse", "HEAD"))
			st, err := e.s.Sync(e.ctx, e.p)
			if err != nil || st.Paused {
				t.Fatalf("after restoring main: %+v %v", st, err)
			}
			if !contains(e.eventKinds(), "sync_resumed") {
				t.Fatalf("no sync_resumed event: %v", e.eventKinds())
			}
		})
	}
}

// Only a repo Baton made itself that has no branch at all gets its main published.
func TestEmptyRepoPublishesMainOnlyForABatonRepo(t *testing.T) {
	for _, c := range []struct {
		owner   string
		publish bool
	}{{"baton", true}, {"Baton", true}, {"home", false}} {
		t.Run(c.owner, func(t *testing.T) {
			e := newEnv(t, nil)
			e.s.Cfg.Server.ForgejoOwner = "baton"
			if _, err := e.db.Exec(`UPDATE project_home SET forgejo_repo = ? WHERE project_id = ?`, c.owner+"/alpha", e.p.ID); err != nil {
				t.Fatal(err)
			}
			git(t, e.bare, "update-ref", "-d", "refs/heads/main")
			_, err := e.s.Sync(e.ctx, e.p)
			published := exec.Command("git", "-C", e.bare, "rev-parse", "--verify", "--quiet", "refs/heads/main").Run() == nil
			if published != c.publish || (!c.publish && !errors.Is(err, ErrBaseGone)) || (c.publish && err != nil) {
				t.Fatalf("published = %v err = %v, want published %v", published, err, c.publish)
			}
		})
	}
}

// A base branch other than main is never published to an empty repo, whoever made it.
func TestEmptyRepoNeverGetsANonMainBase(t *testing.T) {
	x := newAdoptFx(t, "dev", []string{"dev"}, map[string]string{"BACKLOG.md": seedBacklog})
	x.ff.files = map[string]bool{x.key + ":BACKLOG.md": true}
	if _, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true}); err != nil {
		t.Fatal(err)
	}
	p := x.project()
	if _, err := x.db.Exec(`UPDATE project_home SET forgejo_repo = 'baton/lead-engine' WHERE project_id = ?`, p.ID); err != nil {
		t.Fatal(err)
	}
	x.r.Syncer.Cfg.Server.ForgejoOwner = "baton"
	git(t, x.bare, "update-ref", "-d", "refs/heads/dev")
	if _, err := x.r.Syncer.Sync(x.ctx, p); !errors.Is(err, ErrBaseGone) {
		t.Fatalf("Sync = %v, want ErrBaseGone", err)
	}
	if _, err := os.Stat(filepath.Join(x.bare, "refs", "heads", "dev")); err == nil {
		t.Fatal("dev was recreated upstream")
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// A push the protection rule refuses says "the bot cannot push to <base>", not a raw git error.
func TestProtectedBranchPushIsNamed(t *testing.T) {
	e := newEnv(t, nil)
	hook := filepath.Join(e.bare, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'Forgejo: Not allowed to push to protected branch main' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.serverMove("T-1", backlog.Done)
	b := &Bookkeeper{Syncer: e.s}
	err := b.Flush(e.ctx, e.p)
	if !errors.Is(err, ErrBotCannotPush) || !strings.Contains(err.Error(), "the bot cannot push to main") {
		t.Fatalf("Flush = %v, want a named refusal", err)
	}
	if err := e.s.PushMain(e.ctx, e.p); !errors.Is(err, ErrBotCannotPush) {
		t.Fatalf("PushMain = %v", err)
	}
}

// A project that is already paused for another reason (a conflict, say) and whose base branch then vanishes
// from Forgejo is reported again: its own event and alert, once, not a silent change of the stored reason.
func TestBaseGoneWhileAlreadyPausedAlertsOnTheChange(t *testing.T) {
	e := newEnv(t, nil)
	e.s.Cfg.Server.ForgejoOwner = "baton"
	if _, err := e.db.Exec(`UPDATE project_home SET forgejo_repo = 'home/alpha' WHERE project_id = ?`, e.p.ID); err != nil {
		t.Fatal(err)
	}
	var alerts []string
	e.s.Alert = func(title, _ string) { alerts = append(alerts, title) }
	if err := e.s.save(e.p.ID, State{Paused: true, Reason: "conflict in README.md"}); err != nil {
		t.Fatal(err)
	}
	git(t, e.bare, "branch", "feature", "main")
	git(t, e.bare, "update-ref", "-d", "refs/heads/main")
	for i := 0; i < 3; i++ {
		if _, err := e.s.Sync(e.ctx, e.p); !errors.Is(err, ErrBaseGone) {
			t.Fatalf("round %d: Sync = %v", i, err)
		}
	}
	// Forgejo's other branches come and go: the reason (and so the alert) does not depend on how many.
	git(t, e.bare, "branch", "release", "feature")
	git(t, e.bare, "branch", "-D", "feature")
	for i := 0; i < 2; i++ {
		if _, err := e.s.Sync(e.ctx, e.p); !errors.Is(err, ErrBaseGone) {
			t.Fatalf("after changing branches, round %d: Sync = %v", i, err)
		}
	}
	if len(alerts) != 1 {
		t.Fatalf("alerts = %v, want exactly one for the changed reason", alerts)
	}
	n := 0
	for _, k := range e.eventKinds() {
		if k == "sync_paused" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d sync_paused events, want 1: %v", n, e.eventKinds())
	}
}
