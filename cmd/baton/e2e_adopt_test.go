package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/auth"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/gitsync"
	"baton/internal/projects"
	"baton/internal/satellite"
)

// seedUpstream makes the Forgejo repo owner/name as an existing repo of an adopt org: a bare repo whose
// branches are the given ones (each its own one-commit history, so master is an unrelated old line) and
// whose default branch is def. files are committed on every branch.
func (x *e2e) seedUpstream(owner, name, def string, a fakeAdopted, branches []string, files map[string]string) string {
	x.t.Helper()
	bare := filepath.Join(x.forgejo.root, owner, name+".git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		x.t.Fatal(err)
	}
	gitIn(x.t, bare, "init", "-q", "--bare", "-b", def)
	work := filepath.Join(x.t.TempDir(), "seed")
	if err := os.MkdirAll(work, 0o755); err != nil {
		x.t.Fatal(err)
	}
	gitIn(x.t, work, "init", "-q", "-b", branches[0])
	for i, b := range branches {
		if i > 0 {
			gitIn(x.t, work, "checkout", "-q", "--orphan", b)
			gitIn(x.t, work, "rm", "-rqf", "--ignore-unmatch", ".")
		}
		if err := os.WriteFile(filepath.Join(work, "LINE.txt"), []byte(b+"\n"), 0o644); err != nil {
			x.t.Fatal(err)
		}
		for f, body := range files {
			if err := os.WriteFile(filepath.Join(work, f), []byte(body), 0o644); err != nil {
				x.t.Fatal(err)
			}
		}
		gitIn(x.t, work, "add", "-A")
		gitIn(x.t, work, "commit", "-q", "-m", "line "+b)
		gitIn(x.t, work, "push", "-q", bare, "refs/heads/"+b+":refs/heads/"+b)
	}
	a.Default = def
	x.forgejo.mu.Lock()
	if x.forgejo.adopted == nil {
		x.forgejo.adopted = map[string]fakeAdopted{}
	}
	x.forgejo.adopted[owner+"/"+name] = a
	x.forgejo.mu.Unlock()
	return bare
}

func (x *e2e) passkeyCookie() string {
	x.t.Helper()
	c, err := x.srv.auth.NewSessionVia("e2e passkey", auth.MethodPasskey)
	if err != nil {
		x.t.Fatal(err)
	}
	return c
}

// asCookie runs f with the browser's session cookie replaced.
func (x *e2e) asCookie(c string, f func()) {
	old := x.cookie
	x.cookie = c
	defer func() { x.cookie = old }()
	f()
}

// unescape undoes the HTML escaping of encoding/json so a message can be searched for as written.
func unescape(body string) string {
	return strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&").Replace(body)
}

func decodeReport(t *testing.T, body string) gitsync.AdoptReport {
	t.Helper()
	var rep gitsync.AdoptReport
	if err := json.Unmarshal([]byte(body), &rep); err != nil {
		t.Fatalf("report %q: %v", body, err)
	}
	return rep
}

func refsOf(t *testing.T, bare string) string {
	t.Helper()
	return gitIn(t, bare, "for-each-ref", "--format=%(refname) %(objectname)")
}

// TestE2EAdoptWithoutMacCopy: lead-engine has default branch server-production-state next to an old
// master line and no Mac copy. Adopting it from the browser (preview, then a passkey session) clones the
// default branch, records it as the base, creates BACKLOG.md as the first bookkeeping commit on it, and a
// run, Merge and the sync loop use that branch: master is never the base, never pushed, no branch appears
// or goes away upstream except what Baton's own agent branch and the base's fast-forwards add.
func TestE2EAdoptWithoutMacCopy(t *testing.T) {
	x := newE2E(t)
	bare := x.seedUpstream("exampleorg", "lead-engine", "server-production-state", fakeAdopted{Protected: true},
		[]string{"master", "server-production-state"}, map[string]string{"README.md": "# leads\n"})
	masterBefore := gitIn(t, bare, "rev-parse", "master")
	baseBefore := gitIn(t, bare, "rev-parse", "server-production-state")
	refsBefore := refsOf(t, bare)

	// Preview (any session of the owner's): reads Forgejo and changes nothing.
	code, body := x.browser("POST", "/api/projects/adopt", `{"repo":"exampleorg/lead-engine"}`)
	if code != 200 {
		t.Fatalf("preview: %d %s", code, body)
	}
	rep := decodeReport(t, body)
	if rep.Base != "server-production-state" || rep.Backlog != gitsync.BacklogCreate || len(rep.Refusals) > 0 || rep.Digest == "" || rep.Applied {
		t.Fatalf("preview = %+v", rep)
	}
	if _, err := os.Stat(rep.Dir); err == nil {
		t.Fatal("the preview made the clone")
	}
	if _, err := projects.Get(x.srvEnv.db, "lead-engine"); err == nil {
		t.Fatal("the preview registered the project")
	}

	// A TOTP session may look but not adopt; nothing changes.
	confirm := `{"repo":"exampleorg/lead-engine","confirm":true,"digest":"` + rep.Digest + `"}`
	if code, body := x.browser("POST", "/api/projects/adopt", confirm); code != http.StatusForbidden || !strings.Contains(body, "passkey") {
		t.Fatalf("a TOTP session adopted: %d %s", code, body)
	}
	if _, err := os.Stat(rep.Dir); err == nil {
		t.Fatal("a refused adoption made the clone")
	}
	// A device token cannot adopt through the browser route either.
	if code, _ := x.device("POST", "/api/projects/adopt", confirm); code == 200 {
		t.Fatal("a device token adopted a repo")
	}
	// A stale digest does nothing.
	x.asCookie(x.passkeyCookie(), func() {
		if code, body := x.browser("POST", "/api/projects/adopt", `{"repo":"exampleorg/lead-engine","confirm":true,"digest":"stale"}`); code != http.StatusConflict {
			t.Fatalf("stale digest: %d %s", code, body)
		}
		if _, err := os.Stat(rep.Dir); err == nil {
			t.Fatal("a stale digest made the clone")
		}
		code, body := x.browser("POST", "/api/projects/adopt", confirm)
		if code != 200 {
			t.Fatalf("adopt: %d %s", code, body)
		}
		if got := decodeReport(t, body); !got.Applied || got.ProjectID == "" || got.Backlog != gitsync.BacklogCreate {
			t.Fatalf("adopted = %+v", got)
		}
	})
	p, err := projects.Get(x.srvEnv.db, "lead-engine")
	if err != nil {
		t.Fatal(err)
	}
	h, err := satellite.GetHome(x.srvEnv.db, p.ID)
	if err != nil || h.Home != satellite.HomeServer || h.ForgejoRepo != "exampleorg/lead-engine" || h.BaseBranch != "server-production-state" || !h.DispatchHold {
		t.Fatalf("home = %+v %v", h, err)
	}
	if br := gitIn(t, p.Path, "symbolic-ref", "--short", "HEAD"); br != "server-production-state" {
		t.Fatalf("clone is on %q", br)
	}
	// Upstream: the base got exactly one bookkeeping commit; master is untouched; no branch was made or removed.
	if got := gitIn(t, bare, "rev-parse", "master"); got != masterBefore {
		t.Fatalf("master moved: %s -> %s", masterBefore, got)
	}
	if gitIn(t, bare, "rev-list", "--count", baseBefore+"..server-production-state") != "1" ||
		!strings.Contains(gitIn(t, bare, "log", "-1", "--format=%s", "server-production-state"), "backlog: create BACKLOG.md") {
		t.Fatalf("no first bookkeeping commit on the base: %s", gitIn(t, bare, "log", "--oneline", "-3", "server-production-state"))
	}
	if n := strings.Count(refsOf(t, bare), "\n") + 1; n != strings.Count(refsBefore, "\n")+1 || strings.Contains(refsOf(t, bare), "refs/heads/main") {
		t.Fatalf("refs upstream changed:\nbefore %s\nafter %s", refsBefore, refsOf(t, bare))
	}
	if kinds := eventKinds(t, x); !strings.Contains(kinds, "home_adopt") {
		t.Fatalf("no audit event: %s", kinds)
	}
	// A second adoption is refused as already homed.
	x.asCookie(x.passkeyCookie(), func() {
		if code, body := x.browser("POST", "/api/projects/adopt", `{"repo":"exampleorg/Lead-Engine","confirm":true,"digest":"x"}`); code != http.StatusUnprocessableEntity || !strings.Contains(body, "already homed") {
			t.Fatalf("second adopt: %d %s", code, body)
		}
	})

	// A run (the owner starts it; agents are held) is cut from the base, never from master.
	if code, body := x.browser("POST", "/api/items", `{"project":"`+p.ID+`","title":"Use the base","size":"s"}`); code != 200 {
		t.Fatalf("add: %d %s", code, body)
	}
	it := itemIn(t, p, "Use the base")
	if code, body := x.browser("POST", "/api/runs/"+p.ID+"/"+it.ID, "{}"); code != 200 {
		t.Fatalf("run: %d %s", code, body)
	}
	x.srv.d.Wait()
	run, err := dispatch.GetRun(x.srvEnv.db, p.ID, it.ID)
	if err != nil || run.State != dispatch.StateReview || run.BaseBranch != "server-production-state" {
		t.Fatalf("run = %+v %v", run, err)
	}
	if gitIn(t, p.Path, "merge-base", run.Branch, "server-production-state") != gitIn(t, p.Path, "rev-parse", "server-production-state") ||
		gitIn(t, p.Path, "rev-list", "--count", "server-production-state.."+run.Branch) != "1" {
		t.Fatal("the run branch was not cut from the base branch")
	}
	// Merge lands on the base and pushes it.
	if code, body := x.browser("POST", "/api/reviews/"+p.ID+"/"+it.ID+"/merge", "{}"); code != 200 {
		t.Fatalf("merge: %d %s", code, body)
	}
	if got, want := gitIn(t, bare, "rev-parse", "server-production-state"), gitIn(t, p.Path, "rev-parse", "server-production-state"); got != want {
		t.Fatalf("forgejo base %s, server base %s", got, want)
	}
	if gitIn(t, bare, "show", "server-production-state:thing.go") != "package thing" {
		t.Fatal("the merge did not reach the base branch upstream")
	}
	if got := gitIn(t, bare, "rev-parse", "master"); got != masterBefore {
		t.Fatalf("master moved by the merge: %s", got)
	}
	if strings.Contains(refsOf(t, bare), "refs/heads/main") {
		t.Fatal("a main branch appeared upstream")
	}

	// A clone left on the old master line is never synced, pushed, committed to or run from.
	gitIn(t, p.Path, "checkout", "-q", "-b", "master", "forgejo/master")
	if _, err := x.srv.syncer.Sync(x.ctx, p); err == nil || !strings.Contains(err.Error(), "base branch") {
		t.Fatalf("Sync on master = %v", err)
	}
	if err := x.srv.syncer.PushMain(x.ctx, p); err == nil || !strings.Contains(err.Error(), "base branch") {
		t.Fatalf("PushMain on master = %v", err)
	}
	if code, body := x.browser("POST", "/api/items", `{"project":"`+p.ID+`","title":"On master","size":"s"}`); code != 200 {
		t.Fatalf("add: %d %s", code, body)
	}
	it2 := itemIn(t, p, "On master")
	if code, body := x.browser("POST", "/api/runs/"+p.ID+"/"+it2.ID, "{}"); code == 200 || !strings.Contains(body, "base branch") {
		t.Fatalf("a run started from master: %d %s", code, body)
	}
	if got := gitIn(t, bare, "rev-parse", "master"); got != masterBefore {
		t.Fatalf("master moved: %s", got)
	}
}

func eventKinds(t *testing.T, x *e2e) string {
	t.Helper()
	evs, err := events.List(x.srvEnv.db, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range evs {
		b.WriteString(e.Kind + " ")
	}
	return b.String()
}

// TestE2EAdoptRefusals: a Yonder name, a repo the bot cannot write, an archived one, a missing one, an owner
// that is not allow-listed and an empty body are refused with the reason, in the preview and when confirming,
// and nothing is cloned.
func TestE2EAdoptRefusals(t *testing.T) {
	x := newE2E(t)
	x.seedUpstream("labs", "labs", "dev", fakeAdopted{ReadOnly: true}, []string{"dev"}, map[string]string{"BACKLOG.md": "# Backlog\n"})
	x.seedUpstream("labs", "old", "dev", fakeAdopted{Archived: true}, []string{"dev"}, nil)
	x.seedUpstream("exampleorg", "yonder-tools", "main", fakeAdopted{}, []string{"main"}, nil)
	x.seedUpstream("exampleorg", "shop", "main", fakeAdopted{}, []string{"main"}, nil)
	// a Yonder project the server knows by name
	if _, err := projects.Sync(x.srvEnv.db, []projects.Project{{ID: "p-shop", Path: "/elsewhere/shop", Name: "shop", Profile: "yonder", Git: true}}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ repo, why string }{
		{"labs/labs", "no push permission"},
		{"labs/old", "archived"},
		{"exampleorg/yonder-tools", "mentions the work profile or a restricted term"},
		{"exampleorg/shop", "has the work profile"},
		{"exampleorg/nothing", "does not exist"},
		{"acme/widget", "forgejo_adopt_owners"},
		{"no-slash", "not <owner>/<repo name>"},
	} {
		t.Run(c.repo, func(t *testing.T) {
			code, body := x.browser("POST", "/api/projects/adopt", `{"repo":"`+c.repo+`"}`)
			rep := decodeReport(t, body)
			if code != 200 || len(rep.Refusals) == 0 || !strings.Contains(strings.Join(rep.Refusals, " "), c.why) {
				t.Fatalf("preview: %d %s", code, body)
			}
			x.asCookie(x.passkeyCookie(), func() {
				if code, body := x.browser("POST", "/api/projects/adopt", `{"repo":"`+c.repo+`","confirm":true,"digest":"x"}`); code != http.StatusUnprocessableEntity || !strings.Contains(unescape(body), c.why) {
					t.Fatalf("confirm: %d %s", code, body)
				}
			})
			if entries, _ := os.ReadDir(x.srvEnv.cfg.Server.ReposDir); len(entries) > 0 {
				t.Fatalf("a refused adoption left %v", entries)
			}
		})
	}
	if code, _ := x.browser("POST", "/api/projects/adopt", `{}`); code != http.StatusBadRequest {
		t.Fatalf("empty body: %d", code)
	}
}

// TestE2EAdoptBacklogPlans: the repo's default branch is dev. BACKLOG.md present: nothing is pushed. Missing and
// the bot may not push (protected): nothing is pushed, the preview says so, and the project is still adopted.
// Missing, the preview says push is fine, but Forgejo refuses the push (a rule the API did not show): Baton
// drops its own commit, reports it and the clone equals Forgejo.
func TestE2EAdoptBacklogPlans(t *testing.T) {
	cases := []struct {
		name    string
		repo    string
		a       fakeAdopted
		files   map[string]string
		plan    string
		reject  bool
		pushed  bool
		warning string
	}{
		{"present", "labs/labs", fakeAdopted{Protected: true}, map[string]string{"BACKLOG.md": "# Backlog\n\n## Ready\n"}, gitsync.BacklogPresent, false, false, ""},
		{"protected", "labs/locked", fakeAdopted{Protected: true, BotCantPush: true}, nil, gitsync.BacklogLocal, false, false, "cannot push to dev"},
		{"refused after all", "labs/surprise", fakeAdopted{Protected: true}, nil, gitsync.BacklogCreate, true, false, "pushing it to dev was refused"},
		{"created", "labs/fresh", fakeAdopted{Protected: true}, nil, gitsync.BacklogCreate, false, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			x := newE2E(t)
			_, name, _ := strings.Cut(c.repo, "/")
			bare := x.seedUpstream("labs", name, "dev", c.a, []string{"dev"}, c.files)
			if c.reject {
				hook := filepath.Join(bare, "hooks", "pre-receive")
				if err := os.WriteFile(hook, []byte("#!/bin/sh\necho protected branch >&2\nexit 1\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			before := gitIn(t, bare, "rev-parse", "dev")
			code, body := x.browser("POST", "/api/projects/adopt", `{"repo":"`+c.repo+`"}`)
			rep := decodeReport(t, body)
			if code != 200 || rep.Base != "dev" || rep.Backlog != c.plan {
				t.Fatalf("preview: %d %s", code, body)
			}
			x.asCookie(x.passkeyCookie(), func() {
				code, body := x.browser("POST", "/api/projects/adopt", `{"repo":"`+c.repo+`","confirm":true,"digest":"`+rep.Digest+`"}`)
				if code != 200 {
					t.Fatalf("adopt: %d %s", code, body)
				}
				got := decodeReport(t, body)
				if c.warning != "" && !strings.Contains(strings.Join(got.Warnings, " "), c.warning) {
					t.Fatalf("warnings = %v, want %q", got.Warnings, c.warning)
				}
				if c.reject && got.Backlog != gitsync.BacklogLocal {
					t.Fatalf("a refused push left the plan %q", got.Backlog)
				}
			})
			after := gitIn(t, bare, "rev-parse", "dev")
			if (after != before) != c.pushed {
				t.Fatalf("upstream dev moved = %v, want %v", after != before, c.pushed)
			}
			p, err := projects.Get(x.srvEnv.db, name)
			if err != nil {
				t.Fatal(err)
			}
			if h, _ := satellite.GetHome(x.srvEnv.db, p.ID); h.BaseBranch != "dev" || !h.DispatchHold {
				t.Fatalf("home = %+v", h)
			}
			if c.reject || c.plan == gitsync.BacklogLocal {
				// the clone is exactly Forgejo's dev (our commit was dropped / never made)
				if gitIn(t, p.Path, "rev-parse", "HEAD") != before {
					t.Fatal("the clone differs from Forgejo's dev")
				}
			}
			if c.plan == gitsync.BacklogLocal && !c.reject {
				if _, err := os.Stat(filepath.Join(p.Path, "BACKLOG.md")); err == nil {
					t.Fatal("a backlog was created although the bot may not push")
				}
			}
		})
	}
}

// TestHomeAdoptCommand: `baton home adopt` previews by default, applies with --yes, refuses a Yonder name,
// and prints the base branch.
func TestHomeAdoptCommand(t *testing.T) {
	x := newE2E(t)
	x.seedUpstream("labs", "labs", "dev", fakeAdopted{Protected: true}, []string{"dev"}, map[string]string{"BACKLOG.md": "# Backlog\n"})
	homeAdopter = func(*env) (*gitsync.Repos, error) { return x.srv.repos, nil }
	t.Cleanup(func() { homeAdopter = defaultHomeAdopter })
	run := func(repo string, yes bool) (int, string) {
		var b bytes.Buffer
		return homeAdopt(x.srvEnv, repo, yes, &b), b.String()
	}
	if code, out := run("labs/labs", false); code != 0 || !strings.Contains(out, "base branch dev") || !strings.Contains(out, "nothing done; run again with --yes") {
		t.Fatalf("preview: %d %s", code, out)
	}
	if _, err := projects.Get(x.srvEnv.db, "labs"); err == nil {
		t.Fatal("the preview registered the project")
	}
	if code, out := run("labs/yonder-thing", true); code == 0 || !strings.Contains(out, "REFUSED") {
		t.Fatalf("a Yonder name was adopted: %d %s", code, out)
	}
	if code, out := run("labs/labs", true); code != 0 || !strings.Contains(out, "is now homed on the server") || !strings.Contains(out, "base branch dev") {
		t.Fatalf("apply: %d %s", code, out)
	}
	p, err := projects.Get(x.srvEnv.db, "labs")
	if err != nil {
		t.Fatal(err)
	}
	if h, _ := satellite.GetHome(x.srvEnv.db, p.ID); h.BaseBranch != "dev" || !h.DispatchHold {
		t.Fatalf("home = %+v", h)
	}
	if br := gitIn(t, p.Path, "symbolic-ref", "--short", "HEAD"); br != "dev" {
		t.Fatalf("clone on %q", br)
	}
	if code, out := run("labs/labs", true); code == 0 || !strings.Contains(out, "already homed") {
		t.Fatalf("second adopt: %d %s", code, out)
	}
}

// `baton home cancel` lists pending moves, cancels one by repo and clears the way for an adoption; it runs on
// the server only.
func TestHomeCancelCommand(t *testing.T) {
	x := newE2E(t)
	x.seedUpstream("labs", "labs", "dev", fakeAdopted{Protected: true}, []string{"dev"}, map[string]string{"BACKLOG.md": "# Backlog\n"})
	homeAdopter = func(*env) (*gitsync.Repos, error) { return x.srv.repos, nil }
	t.Cleanup(func() { homeAdopter = defaultHomeAdopter })
	if _, err := x.srvEnv.db.Exec(`INSERT INTO home_moves (key, device, local_id, created, base_branch) VALUES ('labs/labs', 'd-mac', 'mac-s', ?, 'dev')`, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if code := homeCancel(x.srvEnv, "", &b); code != 0 || !strings.Contains(b.String(), "labs/labs") || !strings.Contains(b.String(), "device d-mac") {
		t.Fatalf("list: %d %s", code, b.String())
	}
	if code, out := func() (int, string) {
		var b bytes.Buffer
		return homeAdopt(x.srvEnv, "labs/labs", true, &b), b.String()
	}(); code == 0 || !strings.Contains(out, "baton home cancel") {
		t.Fatalf("adopt over a fresh pending move: %d %s", code, out)
	}
	b.Reset()
	if code := homeCancel(x.srvEnv, "nothing/here", &b); code == 0 {
		t.Fatalf("cancel of nothing exited 0: %s", b.String())
	}
	b.Reset()
	if code := homeCancel(x.srvEnv, "labs", &b); code != 0 || !strings.Contains(b.String(), "cancelled the pending home move of labs/labs") {
		t.Fatalf("cancel: %d %s", code, b.String())
	}
	b.Reset()
	if code := homeCancel(x.srvEnv, "", &b); code != 0 || !strings.Contains(b.String(), "no pending home moves") {
		t.Fatalf("list after: %d %s", code, b.String())
	}
	b.Reset()
	if code := homeAdopt(x.srvEnv, "labs/labs", true, &b); code != 0 {
		t.Fatalf("adopt after the cancel: %d %s", code, b.String())
	}
	if kinds := eventKinds(t, x); !strings.Contains(kinds, "home_move_cancelled") {
		t.Fatalf("events = %v", kinds)
	}
	// Not on the server: refused.
	var lb bytes.Buffer
	newHome(t)
	if code := run([]string{"home", "cancel"}, &lb); code == 0 {
		t.Fatalf("cancel in the local role exited 0: %s", lb.String())
	}
}
