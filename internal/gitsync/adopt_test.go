package gitsync

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/state"
)

// adoptFx is a Forgejo (fake API over a bare repo) holding exampleorg/lead-engine, plus a server that may
// adopt repos of "exampleorg" and "labs".
type adoptFx struct {
	t    *testing.T
	ctx  context.Context
	dir  string
	db   *state.DB
	cfg  config.Config
	ff   *fakeForgejo
	r    *Repos
	bare string
	key  string
}

// newAdoptFx seeds the bare repo with the given branches (each an unrelated one-commit history, the first is
// the oldest line) and makes def the default branch. files are committed on every branch.
func newAdoptFx(t *testing.T, def string, branches []string, files map[string]string) *adoptFx {
	t.Helper()
	dir := t.TempDir()
	x := &adoptFx{t: t, ctx: context.Background(), dir: dir, key: "exampleorg/lead-engine", bare: filepath.Join(dir, "forgejo", "lead-engine.git")}
	if err := os.MkdirAll(x.bare, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, x.bare, "init", "-q", "--bare", "-b", def)
	work := filepath.Join(dir, "seed")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, work, "init", "-q", "-b", branches[0])
	for i, b := range branches {
		if i > 0 {
			git(t, work, "checkout", "-q", "--orphan", b)
			git(t, work, "rm", "-rqf", "--ignore-unmatch", ".")
		}
		writeFile(t, work, "LINE.txt", b+"\n")
		for f, body := range files {
			writeFile(t, work, f, body)
		}
		git(t, work, "add", "-A")
		git(t, work, "commit", "-q", "-m", "line "+b)
		git(t, work, "push", "-q", x.bare, "refs/heads/"+b+":refs/heads/"+b)
	}
	x.ff = &fakeForgejo{repos: map[string]bool{x.key: true}, defBranch: map[string]string{x.key: def},
		protected: map[string]bool{x.key: true}, ssh: func(string) string { return x.bare }}
	srv := httptest.NewServer(x.ff.handler(t))
	t.Cleanup(srv.Close)
	db, err := state.Open(filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	x.db = db
	x.cfg = config.Default()
	x.cfg.WorkProfileName, x.cfg.RestrictedTerms = "yonder", []string{"yonder"} // the owner's setup
	x.cfg.Role = config.RoleServer
	x.cfg.Server.ReposDir = filepath.Join(dir, "repos")
	x.cfg.Server.ForgejoOwner = "baton"
	x.cfg.Server.ForgejoAdoptOwners = []string{"exampleorg", "labs"}
	x.r = &Repos{Syncer: &Syncer{DB: db, Cfg: x.cfg},
		Forgejo: func() (Forgejo, error) {
			return Forgejo{URL: srv.URL, Owner: "baton", Token: "s3cret", HTTP: srv.Client()}, nil
		}}
	return x
}

func (x *adoptFx) refs() string {
	return git(x.t, x.bare, "for-each-ref", "--format=%(refname) %(objectname)")
}

func (x *adoptFx) project() projects.Project {
	x.t.Helper()
	p, err := projects.Get(x.db, "lead-engine")
	if err != nil {
		x.t.Fatal(err)
	}
	return p
}

// A repo whose default branch is not main is cloned on that branch, which becomes the project's base; an
// old line next to it (master) is never checked out, pushed or touched, and no branch appears upstream.
func TestAdoptUsesTheDefaultBranchNeverTheOldLine(t *testing.T) {
	for _, c := range []struct {
		name, def string
		branches  []string
		other     string
	}{
		{"dev", "dev", []string{"dev"}, ""},
		{"server-production-state next to master", "server-production-state", []string{"master", "server-production-state"}, "master"},
		{"main stays main", "main", []string{"main"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newAdoptFx(t, c.def, c.branches, map[string]string{"README.md": "# x\n"})
			before := x.refs()
			otherBefore := ""
			if c.other != "" {
				otherBefore = git(t, x.bare, "rev-parse", c.other)
			}
			// The preview changes nothing: no clone, no project, no commit upstream.
			rep, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key})
			if err != nil || rep.Base != c.def || rep.Backlog != BacklogCreate || rep.Applied || rep.Digest == "" || len(rep.Steps) == 0 {
				t.Fatalf("preview = %+v %v", rep, err)
			}
			if _, err := os.Stat(rep.Dir); err == nil {
				t.Fatal("the preview made the clone")
			}
			if _, err := projects.Get(x.db, "lead-engine"); err == nil {
				t.Fatal("the preview registered a project")
			}
			if x.refs() != before {
				t.Fatal("the preview changed Forgejo")
			}

			rep, err = x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true, Digest: rep.Digest, Who: "alex@example.com"})
			if err != nil || !rep.Applied || rep.ProjectID == "" {
				t.Fatalf("apply = %+v %v", rep, err)
			}
			p := x.project()
			var base, repo string
			var hold int
			if err := x.db.QueryRow(`SELECT base_branch, forgejo_repo, dispatch_hold FROM project_home WHERE project_id = ?`, p.ID).Scan(&base, &repo, &hold); err != nil ||
				base != c.def || repo != x.key || hold != 1 {
				t.Fatalf("project_home = %q %q hold %d %v", base, repo, hold, err)
			}
			if BaseBranch(x.db, p.ID) != c.def {
				t.Fatalf("BaseBranch = %q", BaseBranch(x.db, p.ID))
			}
			if head := git(t, p.Path, "symbolic-ref", "--short", "HEAD"); head != c.def {
				t.Fatalf("the clone is on %q, want %q", head, c.def)
			}
			// BACKLOG.md was the first bookkeeping commit on the base, pushed.
			if got := git(t, x.bare, "show", c.def+":BACKLOG.md"); !strings.HasPrefix(got, "# Backlog") {
				t.Fatalf("BACKLOG.md upstream = %q", got)
			}
			if n := git(t, x.bare, "rev-list", "--count", c.def); n != "2" {
				t.Fatalf("%s commits on the base, want the seed plus one bookkeeping commit", n)
			}
			if c.other != "" && git(t, x.bare, "rev-parse", c.other) != otherBefore {
				t.Fatalf("%s moved upstream", c.other)
			}
			if after := strings.Count(x.refs(), "\n"); after != strings.Count(before, "\n") {
				t.Fatalf("branches upstream changed:\n%s\n--\n%s", before, x.refs())
			}
			// The audit event names who adopted what.
			var text string
			if err := x.db.QueryRow(`SELECT text FROM events WHERE kind = 'home_adopt' ORDER BY ts DESC LIMIT 1`).Scan(&text); err != nil ||
				!strings.Contains(text, "alex@example.com") || !strings.Contains(text, c.def) {
				t.Fatalf("audit event = %q %v", text, err)
			}
			// A second adoption is refused as already homed.
			if _, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: strings.ToUpper(x.key), Apply: true}); !errors.Is(err, ErrAdoptRefused) || !strings.Contains(err.Error(), "already homed") {
				t.Fatalf("second adopt = %v", err)
			}
		})
	}
}

// After an adoption the sync loop, the bookkeeping commits and the push of the base all use the base
// branch; a clone found on another branch is never synced, committed to or pushed.
func TestAdoptedProjectSyncsBookkeepsAndPushesOnTheBase(t *testing.T) {
	x := newAdoptFx(t, "server-production-state", []string{"master", "server-production-state"}, map[string]string{"BACKLOG.md": seedBacklog})
	if _, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true}); err != nil {
		t.Fatal(err)
	}
	p := x.project()
	masterBefore := git(t, x.bare, "rev-parse", "master")
	if n := git(t, x.bare, "rev-list", "--count", "server-production-state"); n != "1" {
		t.Fatalf("a present BACKLOG.md still got a bookkeeping commit (%s commits)", n)
	}
	// the owner pushes to the base from elsewhere; the sync loop fast-forwards the clone.
	mac := filepath.Join(x.dir, "mac")
	git(t, x.dir, "clone", "-q", "--branch", "server-production-state", x.bare, mac)
	commitIn(t, mac, "mac.txt", "mac\n")
	git(t, mac, "push", "-q", "origin", "server-production-state")
	if _, err := x.r.Syncer.Sync(x.ctx, p); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if _, err := os.Stat(filepath.Join(p.Path, "mac.txt")); err != nil {
		t.Fatal("the base branch did not fast-forward")
	}
	// A backlog edit becomes a bookkeeping commit on the base and is pushed there.
	if err := backlog.OpenStore(p.Path).Update(func(d *backlog.Document) error { return d.Move("T-1", backlog.Done) }); err != nil {
		t.Fatal(err)
	}
	b := &Bookkeeper{Syncer: x.r.Syncer}
	if err := b.Flush(x.ctx, p); err != nil {
		t.Fatal(err)
	}
	if msg := git(t, x.bare, "log", "-1", "--format=%s", "server-production-state"); !strings.HasPrefix(msg, "backlog: ") {
		t.Fatalf("last commit on the base = %q", msg)
	}
	if git(t, x.bare, "rev-parse", "master") != masterBefore {
		t.Fatal("master moved")
	}

	// The clone left on master (checked out by hand): refused everywhere.
	git(t, p.Path, "checkout", "-q", "-b", "master", Remote+"/master")
	if err := backlog.OpenStore(p.Path).Update(func(d *backlog.Document) error { return d.Move("T-2", backlog.Done) }); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"Sync":     func() error { _, err := x.r.Syncer.Sync(x.ctx, p); return err }(),
		"PushMain": x.r.Syncer.PushMain(x.ctx, p),
		"Flush":    b.Flush(x.ctx, p),
	} {
		if err == nil || !strings.Contains(err.Error(), "base branch") {
			t.Errorf("%s on master = %v, want a refusal naming the base branch", name, err)
		}
	}
	if git(t, x.bare, "rev-parse", "master") != masterBefore {
		t.Fatal("master moved after the refusals")
	}
}

// The three backlog plans: present (nothing created), create (first bookkeeping commit pushed) and local (the
// bot may not push to the base: nothing is pushed, the preview and the warnings say so).
func TestAdoptBacklogPlans(t *testing.T) {
	for _, c := range []struct {
		name      string
		files     map[string]string
		noPush    bool
		plan      string
		wantPush  bool
		wantWarns string
	}{
		{"present", map[string]string{"BACKLOG.md": seedBacklog}, false, BacklogPresent, false, ""},
		{"missing and pushable", nil, false, BacklogCreate, true, ""},
		{"missing and the bot may not push", nil, true, BacklogLocal, false, "cannot push to dev"},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newAdoptFx(t, "dev", []string{"dev"}, c.files)
			x.ff.noPush = map[string]bool{x.key: c.noPush}
			x.ff.files = map[string]bool{}
			if _, ok := c.files["BACKLOG.md"]; ok {
				x.ff.files[x.key+":BACKLOG.md"] = true
			}
			before := git(t, x.bare, "rev-parse", "dev")
			rep, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true})
			if err != nil || rep.Backlog != c.plan {
				t.Fatalf("adopt = %+v %v", rep, err)
			}
			if moved := git(t, x.bare, "rev-parse", "dev") != before; moved != c.wantPush {
				t.Fatalf("upstream moved = %v, want %v", moved, c.wantPush)
			}
			if c.wantWarns != "" && !strings.Contains(strings.Join(rep.Warnings, " "), c.wantWarns) {
				t.Fatalf("warnings = %v, want %q", rep.Warnings, c.wantWarns)
			}
			if c.plan == BacklogLocal {
				all := strings.Join(rep.Warnings, " ")
				for _, want := range []string{"stay local on the VM", `"the bot cannot push to dev"`, "carry that local BACKLOG.md commit"} {
					if !strings.Contains(all, want) {
						t.Errorf("warnings %q lack %q", all, want)
					}
				}
				if _, err := os.Stat(filepath.Join(x.project().Path, "BACKLOG.md")); err == nil {
					t.Fatal("a backlog was written although nothing may be pushed")
				}
			}
		})
	}
}

// A push Forgejo refuses at the end (a rule the API did not show) is undone: our commit is dropped, the
// file stays out of git, nothing upstream changes and the result says so.
func TestAdoptRefusedPushDropsItsOwnCommit(t *testing.T) {
	x := newAdoptFx(t, "dev", []string{"dev"}, nil)
	hook := filepath.Join(x.bare, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho protected >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	before := git(t, x.bare, "rev-parse", "dev")
	rep, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true})
	if err != nil || !rep.Applied || rep.Backlog != BacklogLocal || !strings.Contains(strings.Join(rep.Warnings, " "), "pushing it to dev was refused") {
		t.Fatalf("adopt = %+v %v", rep, err)
	}
	p := x.project()
	if git(t, x.bare, "rev-parse", "dev") != before || git(t, p.Path, "rev-parse", "HEAD") != before {
		t.Fatal("a refused push left a commit behind")
	}
	if st := git(t, p.Path, "status", "--porcelain"); !strings.Contains(st, "BACKLOG.md") {
		t.Fatalf("the backlog is not kept locally: %q", st)
	}
}

// Everything that must be refused is refused, in the preview and when applying, with the reason, and nothing
// is cloned, registered or pushed.
func TestAdoptRefusals(t *testing.T) {
	for _, c := range []struct {
		name  string
		repo  string
		setup func(x *adoptFx)
		why   string
	}{
		{"not owner/name", "lead-engine", nil, "not <owner>/<repo name>"},
		{"bad name", "exampleorg/a b", nil, "not <owner>/<repo name>"},
		{"owner not allow-listed", "acme/lead-engine", nil, "forgejo_adopt_owners"},
		{"Yonder in the owner", "yonder-team/x", func(x *adoptFx) {
			x.cfg.Server.ForgejoAdoptOwners = append(x.cfg.Server.ForgejoAdoptOwners, "yonder-team")
		}, "mentions the work profile or a restricted term"},
		{"Yonder in the name", "exampleorg/Yonder-Tools", nil, "mentions the work profile or a restricted term"},
		{"a yonder project of that name on the server", "exampleorg/lead-engine", func(x *adoptFx) {
			if _, err := projects.Sync(x.db, []projects.Project{{ID: "p-n", Path: "/elsewhere/lead-engine", Name: "lead-engine", Profile: "yonder", Git: true}}); err != nil {
				x.t.Fatal(err)
			}
		}, "has the work profile"},
		{"a yonder project the Mac reports", "exampleorg/lead-engine", func(x *adoptFx) {
			x.r.WorkNames = func() ([]string, error) { return []string{"other", "Lead-Engine"}, nil }
		}, "has the work profile"},
		{"the Mac's Yonder names cannot be read", "exampleorg/lead-engine", func(x *adoptFx) {
			x.r.WorkNames = func() ([]string, error) { return nil, errors.New("db locked") }
		}, "cannot tell whether"},
		{"already homed", "exampleorg/lead-engine", func(x *adoptFx) {
			if _, err := x.db.Exec(`INSERT INTO project_home (project_id, home, forgejo_repo) VALUES ('other', 'server', 'exampleorg/Lead-Engine')`); err != nil {
				x.t.Fatal(err)
			}
		}, "already homed"},
		{"a pending move does not hide a homed repo", "exampleorg/lead-engine", func(x *adoptFx) {
			if _, err := x.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES ('exampleorg/lead-engine', 'd', 'l', 'p')`); err != nil {
				x.t.Fatal(err)
			}
		}, "already homed"},
		{"a home move from the Mac is pending", "exampleorg/lead-engine", func(x *adoptFx) {
			if _, err := x.db.Exec(`INSERT INTO home_moves (key, device, local_id, created) VALUES ('exampleorg/lead-engine', 'd-mac', 'l', ?)`, x.r.Syncer.now().Unix()); err != nil {
				x.t.Fatal(err)
			}
		}, "is pending"},
		{"missing repo", "exampleorg/nothing", nil, "does not exist"},
		{"the bot cannot push", "exampleorg/lead-engine", func(x *adoptFx) { x.ff.readOnly = map[string]bool{x.key: true} }, "no push permission"},
		{"archived", "exampleorg/lead-engine", func(x *adoptFx) { x.ff.archived = map[string]bool{x.key: true} }, "archived"},
		{"empty repo", "exampleorg/lead-engine", func(x *adoptFx) { x.ff.empty = map[string]bool{x.key: true} }, "no commits"},
		{"the default branch does not exist", "exampleorg/lead-engine", func(x *adoptFx) { x.ff.noBranch = map[string]bool{x.key: true} }, "no such branch"},
		{"an agent branch name as default", "exampleorg/lead-engine", func(x *adoptFx) { x.ff.defBranch[x.key] = "baton/T-1" }, "unusable"},
		{"an option-like default branch", "exampleorg/lead-engine", func(x *adoptFx) { x.ff.defBranch[x.key] = "--upload-pack=x" }, "unusable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := newAdoptFx(t, "dev", []string{"dev"}, nil)
			if c.setup != nil {
				c.setup(x)
			}
			x.r.Syncer.Cfg = x.cfg
			before := x.refs()
			for _, apply := range []bool{false, true} {
				rep, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: c.repo, Apply: apply})
				if !errors.Is(err, ErrAdoptRefused) || !strings.Contains(err.Error(), c.why) || len(rep.Refusals) == 0 || rep.Applied {
					t.Fatalf("apply=%v: rep %+v err %v, want a refusal containing %q", apply, rep, err, c.why)
				}
			}
			if entries, _ := os.ReadDir(x.cfg.Server.ReposDir); len(entries) > 0 {
				t.Fatalf("a refusal left %v behind", entries)
			}
			if x.refs() != before {
				t.Fatal("a refusal changed Forgejo")
			}
			var n int
			if err := x.db.QueryRow(`SELECT COUNT(*) FROM projects WHERE name = 'lead-engine' AND profile = 'private'`).Scan(&n); err != nil || n != 0 {
				t.Fatalf("a refusal registered a project (%d)", n)
			}
		})
	}
}

// Applying with the digest of an older preview does nothing when the repo changed since (here: its default
// branch).
func TestAdoptDigestGuardsAChangedRepo(t *testing.T) {
	x := newAdoptFx(t, "dev", []string{"dev", "release"}, nil)
	rep, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key})
	if err != nil {
		t.Fatal(err)
	}
	x.ff.defBranch[x.key] = "release" // the owner changed the default branch after the preview
	if _, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true, Digest: rep.Digest}); !errors.Is(err, ErrAdoptChanged) {
		t.Fatalf("apply with a stale digest = %v", err)
	}
	if _, err := os.Stat(rep.Dir); err == nil {
		t.Fatal("a stale digest made the clone")
	}
	if got, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true}); err != nil || got.Base != "release" {
		t.Fatalf("apply = %+v %v", got, err)
	}
}

// A repo of the create owner keeps main as its base without asking Forgejo; an old row without a base
// (before migration 00023) reads as main.
func TestCreateOwnerCloneKeepsMain(t *testing.T) {
	dir := t.TempDir()
	bare := filepath.Join(dir, "g.git")
	seedBare(t, bare, "# g\n")
	db, err := state.Open(filepath.Join(dir, "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	cfg := config.Default()
	cfg.Server.ReposDir = filepath.Join(dir, "repos")
	r := &Repos{Syncer: &Syncer{DB: db, Cfg: cfg}} // no Forgejo: nothing may be asked
	id, err := r.CloneProject(context.Background(), "baton", "g", bare)
	if err != nil {
		t.Fatal(err)
	}
	if got := BaseBranch(db, id); got != "main" {
		t.Fatalf("BaseBranch = %q", got)
	}
	if got := BaseBranch(db, "no-such-project"); got != "" {
		t.Fatalf("BaseBranch of an unknown project = %q, want empty", got)
	}
}

func TestValidBaseBranch(t *testing.T) {
	for b, ok := range map[string]bool{
		"main": true, "dev": true, "server-production-state": true, "release/1.2": true,
		"": false, "-x": false, "--upload-pack=x": false, "a..b": false, "a b": false, "a:b": false, "x.lock": false,
		"baton/T-1-run": false, "/lead": false, "trail/": false, "a@{1}": false, "a\x00b": false, "a\\b": false, "q?": false,
	} {
		if err := ValidBaseBranch(b); (err == nil) != ok {
			t.Errorf("ValidBaseBranch(%q) = %v, want ok=%v", b, err, ok)
		}
	}
}

// A project on a non-main base is rekeyed on that base: the clone's dev is compared with the target's dev and
// pushed there; no main branch is made on the target.
func TestRekeyUsesTheBaseBranch(t *testing.T) {
	x := newAdoptFx(t, "dev", []string{"dev"}, map[string]string{"BACKLOG.md": seedBacklog})
	x.ff.files = map[string]bool{x.key + ":BACKLOG.md": true}
	if _, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true}); err != nil {
		t.Fatal(err)
	}
	p := x.project()
	commitIn(t, p.Path, "ahead.txt", "ahead\n")
	target := filepath.Join(x.dir, "forgejo", "other.git")
	git(t, x.dir, "clone", "-q", "--bare", x.bare, target) // the target repo starts as a copy: same dev
	x.ff.repos["labs/other"] = true
	x.ff.defBranch["labs/other"] = "dev"
	x.ff.ssh = func(key string) string {
		if key == "labs/other" {
			return target
		}
		return x.bare
	}
	f, _ := x.r.Forgejo()
	rk := &Rekeyer{DB: x.db, Syncer: x.r.Syncer, AdoptOwners: []string{"exampleorg", "labs"}, CreateOwner: "baton",
		Forgejo: func() (Forgejo, error) { return f, nil }}
	rep, err := rk.Rekey(x.ctx, "lead-engine", "labs/other", false)
	if err != nil || rep.Base != "dev" || rep.Relation != RelPush {
		t.Fatalf("preview = %+v %v", rep, err)
	}
	if rep, err = rk.Rekey(x.ctx, "lead-engine", "labs/other", true); err != nil || !rep.Applied {
		t.Fatalf("apply = %+v %v", rep, err)
	}
	if git(t, target, "rev-parse", "dev") != git(t, p.Path, "rev-parse", "dev") {
		t.Fatal("the clone's dev was not pushed to the target")
	}
	if out := git(t, target, "branch", "--list", "main"); out != "" {
		t.Fatalf("a main branch appeared on the target: %q", out)
	}
	if BaseBranch(x.db, p.ID) != "dev" {
		t.Fatalf("the base changed to %q", BaseBranch(x.db, p.ID))
	}
}

func (x *adoptFx) pendingMove(created int64, device string) {
	x.t.Helper()
	if _, err := x.db.Exec(`INSERT INTO home_moves (key, device, local_id, created, base_branch) VALUES (?, ?, 'mac-pl', ?, 'dev')`, x.key, device, created); err != nil {
		x.t.Fatal(err)
	}
}

func (x *adoptFx) movesLeft() int {
	x.t.Helper()
	var n int
	if err := x.db.QueryRow(`SELECT COUNT(*) FROM home_moves`).Scan(&n); err != nil {
		x.t.Fatal(err)
	}
	return n
}

// A pending home move younger than the TTL blocks the adoption and says how to get past it; one older than
// the TTL died half-way and is replaced by the adoption, with an audit event. Cancelling clears a fresh one.
func TestAdoptPendingMoves(t *testing.T) {
	t.Run("a fresh pending move blocks, naming the way out", func(t *testing.T) {
		x := newAdoptFx(t, "dev", []string{"dev"}, nil)
		x.pendingMove(x.r.Syncer.now().Add(-10*time.Minute).Unix(), "d-mac")
		rep, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true})
		if !errors.Is(err, ErrAdoptRefused) || len(rep.Refusals) != 1 || !strings.Contains(rep.Refusals[0], "baton home cancel") || !strings.Contains(rep.Refusals[0], "d-mac") {
			t.Fatalf("adopt = %+v %v", rep, err)
		}
		if x.movesLeft() != 1 {
			t.Fatal("a refused adoption removed the pending move")
		}
	})
	t.Run("a stale pending move is replaced and audited", func(t *testing.T) {
		x := newAdoptFx(t, "dev", []string{"dev"}, nil)
		x.pendingMove(x.r.Syncer.now().Add(-2*PendingMoveTTL).Unix(), "d-mac")
		pv, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key})
		if err != nil || !strings.Contains(strings.Join(pv.Steps, "\n"), "replace the stale home move") {
			t.Fatalf("preview = %+v %v", pv, err)
		}
		if x.movesLeft() != 1 {
			t.Fatal("the preview removed the stale move")
		}
		rep, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true, Digest: pv.Digest, Who: "alex@example.com"})
		if err != nil || !rep.Applied {
			t.Fatalf("apply = %+v %v", rep, err)
		}
		if x.movesLeft() != 0 {
			t.Fatal("the stale move is still there")
		}
		var text string
		if err := x.db.QueryRow(`SELECT text FROM events WHERE kind = 'home_move_cancelled'`).Scan(&text); err != nil || !strings.Contains(text, "alex@example.com") || !strings.Contains(text, "d-mac") {
			t.Fatalf("audit = %q %v", text, err)
		}
	})
	t.Run("a move being cloned blocks, even when it is stale by age, until the clone window passes", func(t *testing.T) {
		x := newAdoptFx(t, "dev", []string{"dev"}, nil)
		now := x.r.Syncer.now()
		x.pendingMove(now.Add(-3*time.Hour).Unix(), "d-mac") // older than the TTL
		if _, err := x.db.Exec(`UPDATE home_moves SET cloning_at = ?`, now.Add(-time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
		rep, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true})
		if !errors.Is(err, ErrAdoptRefused) || len(rep.Refusals) != 1 || !strings.Contains(rep.Refusals[0], "cloning") {
			t.Fatalf("adopt during a clone = %+v %v", rep, err)
		}
		if x.movesLeft() != 1 {
			t.Fatal("the adoption removed a move that is being cloned")
		}
		// The mark expired (a clone that died): the stale move is replaced.
		if _, err := x.db.Exec(`UPDATE home_moves SET cloning_at = ?`, now.Add(-CloneWindow-time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
		if _, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true}); err != nil {
			t.Fatalf("adopt after the window = %v", err)
		}
		if x.movesLeft() != 0 {
			t.Fatal("the stale move is still there")
		}
	})
	t.Run("a clone that begins after the preview still wins", func(t *testing.T) {
		x := newAdoptFx(t, "dev", []string{"dev"}, nil)
		now := x.r.Syncer.now()
		x.pendingMove(now.Add(-3*time.Hour).Unix(), "d-mac")
		pv, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key}) // sees a stale move it may replace
		if err != nil || pv.stale == nil {
			t.Fatalf("preview = %+v %v", pv, err)
		}
		if _, err := x.db.Exec(`UPDATE home_moves SET cloning_at = ?`, now.Unix()); err != nil { // the clone starts now
			t.Fatal(err)
		}
		if err := deleteStaleMove(x.db, pv.stale.Key, now); !errors.Is(err, ErrMoveCloning) || x.movesLeft() != 1 {
			t.Fatalf("deleteStaleMove = %v, moves %d: removed a move that began cloning", err, x.movesLeft())
		}
	})
	t.Run("cancelling a fresh move frees the repo", func(t *testing.T) {
		x := newAdoptFx(t, "dev", []string{"dev"}, nil)
		x.pendingMove(x.r.Syncer.now().Unix(), "d-mac")
		if _, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true}); !errors.Is(err, ErrAdoptRefused) {
			t.Fatalf("adopt = %v", err)
		}
		if _, err := CancelMove(x.db, x.key, "cli", x.r.Syncer.now()); err != nil {
			t.Fatal(err)
		}
		if _, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true}); err != nil {
			t.Fatalf("adopt after the cancel = %v", err)
		}
	})
}

func TestCancelMove(t *testing.T) {
	x := newAdoptFx(t, "dev", []string{"dev"}, nil)
	now := x.r.Syncer.now()
	for _, q := range []string{
		`INSERT INTO home_moves (key, device, local_id, created) VALUES ('exampleorg/lead-engine', 'd1', 'mac-pl', ` + strconv.FormatInt(now.Unix(), 10) + `)`,
		`INSERT INTO home_moves (key, device, local_id, created) VALUES ('labs/labs', 'd1', 'mac-s', 1)`,
		`INSERT INTO home_moves (key, device, local_id, created) VALUES ('home/labs', 'd2', 'mac-s2', 1)`,
	} {
		if _, err := x.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	list, err := ListPendingMoves(x.db, now)
	if err != nil || len(list) != 3 || !list[0].Stale || list[2].Stale || list[2].Key != "exampleorg/lead-engine" {
		t.Fatalf("list = %+v %v", list, err)
	}
	for _, c := range []struct{ ref, err string }{
		{"", "give the repo"},
		{"nothing/here", "no pending home move matches"},
		{"labs", "matches several"}, // labs/labs and home/labs
		{"mac-s2x", "no pending home move matches"},
	} {
		if _, err := CancelMove(x.db, c.ref, "cli", now); err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("CancelMove(%q) = %v, want %q", c.ref, err, c.err)
		}
	}
	if x.movesLeft() != 3 {
		t.Fatal("a refused cancel removed something")
	}
	for _, ref := range []string{"EXAMPLEORG/lead-engine", "mac-s2", "labs/labs"} {
		m, err := CancelMove(x.db, ref, "alex@example.com", now)
		if err != nil {
			t.Fatalf("CancelMove(%q) = %v", ref, err)
		}
		_ = m
	}
	if x.movesLeft() != 0 {
		t.Fatal("moves left")
	}
	var n int
	if err := x.db.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = 'home_move_cancelled' AND text LIKE '%alex@example.com%'`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("audit events = %d %v", n, err)
	}
}

// A sync running while the adoption sets BACKLOG.md up never finds a half-written or half-set-up clone: the
// clone is built beside the project path and renamed into place complete, the project is registered only
// afterwards, the file is created under the BACKLOG.md lock, and the result is one commit on the base,
// upstream and local. The test forces the overlap: the adoption's first git call inside the finished clone
// waits until the sync loop's fetch has started.
func TestAdoptWhileASyncRuns(t *testing.T) {
	x := newAdoptFx(t, "dev", []string{"dev"}, nil)
	p := x.r.projectFor("exampleorg", "lead-engine")
	fetching := make(chan struct{})
	var once sync.Once
	x.r.Syncer.Git = func(ctx context.Context, dir string, args ...string) (string, error) {
		if dir == p.Path {
			switch subcommand(args) {
			case "fetch":
				once.Do(func() { close(fetching) })
			case "symbolic-ref": // createBacklog, under the BACKLOG.md lock
				select {
				case <-fetching:
				case <-time.After(30 * time.Second):
				}
			}
		}
		return RunGit(ctx, dir, args...)
	}
	stop := make(chan struct{})
	done := make(chan []error)
	go func() { // the sync loop of a server that already knows the path
		var errs []error
		for {
			select {
			case <-stop:
				done <- errs
				return
			default:
			}
			if _, err := os.Stat(filepath.Join(p.Path, ".git")); err != nil {
				continue
			}
			if _, err := x.r.Syncer.Sync(x.ctx, p); err != nil && !strings.Contains(err.Error(), "base branch") {
				errs = append(errs, err)
			}
		}
	}()
	rep, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true})
	close(stop)
	errs := <-done
	if err != nil || !rep.Applied || rep.Backlog != BacklogCreate {
		t.Fatalf("adopt = %+v %v", rep, err)
	}
	select {
	case <-fetching:
	default:
		t.Fatal("no sync ran while the adoption was setting the clone up")
	}
	for _, e := range errs {
		t.Errorf("a concurrent Sync failed: %v", e)
	}
	if n := git(t, x.bare, "rev-list", "--count", "dev"); n != "2" {
		t.Fatalf("%s commits on dev upstream, want 2", n)
	}
	if git(t, p.Path, "rev-parse", "HEAD") != git(t, x.bare, "rev-parse", "dev") {
		t.Fatal("the clone and Forgejo differ")
	}
	x.noCloneLeftovers()
}

// noCloneLeftovers fails when the repos directory holds anything but the project's own directory.
func (x *adoptFx) noCloneLeftovers() {
	x.t.Helper()
	ents, err := os.ReadDir(x.cfg.Server.ReposDir)
	if err != nil {
		x.t.Fatal(err)
	}
	for _, e := range ents {
		if strings.Contains(e.Name(), ".cloning-") {
			x.t.Errorf("a temporary clone directory is left behind: %s", e.Name())
		}
	}
}

// A clone that fails (here: the base branch is not on Forgejo) leaves nothing at the project path and no
// temporary directory beside it, and a later clone works.
func TestFailedCloneLeavesNothingAtTheProjectPath(t *testing.T) {
	x := newAdoptFx(t, "dev", []string{"dev"}, nil)
	p := x.r.projectFor("exampleorg", "lead-engine")
	err := x.r.Syncer.CloneBase(x.ctx, p, x.bare, "nope")
	if err == nil || !strings.Contains(err.Error(), "clone") {
		t.Fatalf("CloneBase of a missing branch = %v, want a clone failure", err)
	}
	if _, serr := os.Lstat(p.Path); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("a failed clone left %s behind (%v)", p.Path, serr)
	}
	x.noCloneLeftovers()
	if err := x.r.Syncer.CloneBase(x.ctx, p, x.bare, "dev"); err != nil {
		t.Fatalf("clone after a failed one: %v", err)
	}
	if got := git(t, p.Path, "symbolic-ref", "--short", "HEAD"); got != "dev" {
		t.Fatalf("HEAD = %q", got)
	}
	x.noCloneLeftovers()
}

// A clone is checked before it is put in place, and a path that got occupied while cloning is never
// overwritten (an empty directory is, as a plain git clone would fill it).
func TestCloneRefusesAnOccupiedProjectPath(t *testing.T) {
	x := newAdoptFx(t, "dev", []string{"dev"}, nil)
	p := x.r.projectFor("exampleorg", "lead-engine")
	x.r.Syncer.Git = func(ctx context.Context, dir string, args ...string) (string, error) {
		out, err := RunGit(ctx, dir, args...)
		if subcommand(args) == "clone" { // someone takes the path while the clone runs
			if merr := os.MkdirAll(p.Path, 0o755); merr != nil {
				t.Error(merr)
			}
			writeFile(t, p.Path, "mine.txt", "keep\n")
		}
		return out, err
	}
	err := x.r.Syncer.CloneBase(x.ctx, p, x.bare, "dev")
	if err == nil || !strings.Contains(err.Error(), "appeared while cloning") {
		t.Fatalf("CloneBase = %v, want a refusal", err)
	}
	if b, rerr := os.ReadFile(filepath.Join(p.Path, "mine.txt")); rerr != nil || string(b) != "keep\n" {
		t.Fatalf("the occupied path was changed: %q %v", b, rerr)
	}
	if _, serr := os.Stat(filepath.Join(p.Path, ".git")); serr == nil {
		t.Fatal("the clone was moved into an occupied path")
	}
	x.noCloneLeftovers()
}

// The clone keeps the mode a plain git clone gives under the same umask (the temporary directory must not
// be 0700: on the server the agent user, in the repos group, has to read the project directory), also when an
// empty directory was already at the path. Not parallel: it sets the process umask.
func TestCloneDirModeFollowsTheUmask(t *testing.T) {
	old := syscall.Umask(0o027)
	defer syscall.Umask(old)
	x := newAdoptFx(t, "dev", []string{"dev"}, nil)
	plain := filepath.Join(x.dir, "plain-clone")
	git(t, x.dir, "clone", "-q", "--branch", "dev", x.bare, plain)
	fi, err := os.Stat(plain)
	if err != nil {
		t.Fatal(err)
	}
	want := fi.Mode().Perm()
	if want&0o050 != 0o050 {
		t.Fatalf("a plain clone under umask 027 is %v, want group r-x", want)
	}
	for _, empty := range []bool{false, true} {
		p := x.r.projectFor("exampleorg", "lead-engine")
		if err := os.RemoveAll(p.Path); err != nil {
			t.Fatal(err)
		}
		if empty {
			if err := os.MkdirAll(p.Path, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := x.r.Syncer.CloneBase(x.ctx, p, x.bare, "dev"); err != nil {
			t.Fatalf("CloneBase (empty dir there: %v): %v", empty, err)
		}
		got, err := os.Stat(p.Path)
		if err != nil {
			t.Fatal(err)
		}
		if got.Mode().Perm() != want {
			t.Errorf("project dir mode (empty dir there: %v) = %v, want %v as a plain git clone gives", empty, got.Mode().Perm(), want)
		}
	}
}

// A file or symlink at the path is never removed or replaced.
func TestCloneNeverReplacesAFileAtTheProjectPath(t *testing.T) {
	x := newAdoptFx(t, "dev", []string{"dev"}, nil)
	p := x.r.projectFor("exampleorg", "lead-engine")
	x.r.Syncer.Git = func(ctx context.Context, dir string, args ...string) (string, error) {
		out, err := RunGit(ctx, dir, args...)
		if subcommand(args) == "clone" {
			if err := os.Symlink(x.dir, p.Path); err != nil {
				t.Error(err)
			}
		}
		return out, err
	}
	err := x.r.Syncer.CloneBase(x.ctx, p, x.bare, "dev")
	if err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("CloneBase = %v, want a refusal", err)
	}
	if fi, lerr := os.Lstat(p.Path); lerr != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the symlink at the path was removed (%v)", lerr)
	}
	x.noCloneLeftovers()
}

// Nothing is committed to a clone that is not on the base branch: a clone left elsewhere is refused, and the
// BACKLOG.md plan never runs.
func TestAdoptRefusesToCommitOffTheBase(t *testing.T) {
	x := newAdoptFx(t, "dev", []string{"dev", "master"}, nil)
	// A leftover clone from an earlier attempt, on master, with the right remote.
	dir := x.r.Syncer.RepoDirFor("exampleorg", "lead-engine")
	git(t, x.dir, "clone", "-q", "--origin", Remote, "--branch", "master", x.bare, dir)
	before := x.refs()
	_, err := x.r.Adopt(x.ctx, AdoptRequest{Repo: x.key, Apply: true})
	if err == nil || !strings.Contains(err.Error(), "not on its base branch") {
		t.Fatalf("adopt = %v, want a refusal naming the base branch", err)
	}
	if x.refs() != before {
		t.Fatal("Forgejo changed")
	}
	if _, serr := os.Stat(filepath.Join(dir, "BACKLOG.md")); serr == nil {
		t.Fatal("BACKLOG.md was written into a clone on master")
	}
	if _, perr := projects.Get(x.db, "lead-engine"); perr == nil {
		t.Fatal("a failed adoption registered the project")
	}
}
