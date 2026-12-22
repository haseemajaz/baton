package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/alerts"
	"baton/internal/config"
	"baton/internal/notify"
	"baton/internal/projects"
	"baton/internal/satellite"
	"baton/internal/settings"
)

// legacyHome is a home whose database was written by a build that always said "yonder" (data, no
// marker). The config it ends with is written by the caller.
func legacyHome(t *testing.T) string {
	t.Helper()
	home := newHome(t)
	writeProfileConfig(t, home, "work_profile_name = \"yonder\"\n")
	e, err := openEnv()
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO projects (id, name, path, profile, track) VALUES ('p-old', 'shop', '` + filepath.Join(home, "code", "work", "shop") + `', 'yonder', 1)`,
		`INSERT INTO project_keys (key, device, local_id, project_id) VALUES ('yonder-1', 'pseudonym', 'p-old', 'p-old')`,
		`DELETE FROM settings WHERE key = 'work_profile_applied'`, // written by a build that never wrote a marker
	} {
		if _, err := e.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	e.close()
	return home
}

func openExplicit(t *testing.T, home, extra string) *env {
	t.Helper()
	writeProfileConfig(t, home, extra)
	e, err := openEnv()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.close)
	return e
}

// A database that predates work_profile_name, opened with a config that does not set it, is refused:
// nothing is renamed, no marker is written, and the message says where the instructions are.
func TestOldDatabaseWithoutTheKeyIsRefused(t *testing.T) {
	home := legacyHome(t)
	writeProfileConfig(t, home, "")
	_, err := openEnv()
	if err == nil {
		t.Fatal("started on an old database without work_profile_name")
	}
	for _, want := range []string{"work_profile_name", "docs/upgrade-0.x.md", "refusing to start", "restricted_terms", "[[git.name_rule]]"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	// Read-only access (doctor) still works and sees the data unchanged.
	e, err := openEnvNoMigrate()
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	var profile string
	if err := e.db.QueryRow(`SELECT profile FROM projects WHERE id = 'p-old'`).Scan(&profile); err != nil || profile != "yonder" {
		t.Fatalf("profile = %q, %v", profile, err)
	}
	if got := settings.Get(e.db, "work_profile_applied", "unset"); got != "unset" {
		t.Fatalf("marker written: %q", got)
	}
	if fs, _ := upgradeFindings(e); len(fs) == 0 || fs[0].Name != findingWorkProfile || strings.Contains(fs[0].Alert, "yonder") {
		t.Fatalf("findings: %+v", fs)
	}
}

// Setting the key to the stored name starts without changing anything; the marker is then sticky.
func TestMarkerIsSticky(t *testing.T) {
	home := legacyHome(t)
	e := openExplicit(t, home, "work_profile_name = \"yonder\"\n")
	var profile string
	if err := e.db.QueryRow(`SELECT profile FROM projects WHERE id = 'p-old'`).Scan(&profile); err != nil || profile != "yonder" {
		t.Fatalf("profile = %q, %v", profile, err)
	}
	if got := settings.Get(e.db, "work_profile_applied", ""); got != "yonder" {
		t.Fatalf("marker = %q", got)
	}
	e.close()
	writeProfileConfig(t, home, "") // the key is dropped again
	if _, err := openEnv(); err == nil || !strings.Contains(err.Error(), "docs/upgrade-0.x.md") {
		t.Fatalf("a config that drops the key started: %v", err)
	}
}

// With another name the stored profile and pseudonyms are renamed once.
func TestExplicitWorkProfileNameStillRenamesOnce(t *testing.T) {
	home := legacyHome(t)
	e := openExplicit(t, home, "work_profile_name = \"acme\"\n")
	var profile, key string
	if err := e.db.QueryRow(`SELECT profile FROM projects WHERE id = 'p-old'`).Scan(&profile); err != nil || profile != "acme" {
		t.Fatalf("profile = %q, %v", profile, err)
	}
	if err := e.db.QueryRow(`SELECT key FROM project_keys WHERE local_id = 'p-old'`).Scan(&key); err != nil || key != "acme-1" {
		t.Fatalf("pseudonym = %q, %v", key, err)
	}
}

// A new database starts without the key (the default name) and keeps starting; nothing is inferred.
func TestNewDatabaseStartsWithoutTheKey(t *testing.T) {
	home := newHome(t)
	for i := 0; i < 2; i++ {
		e := openExplicit(t, home, "")
		if got := settings.Get(e.db, "work_profile_applied", ""); got != "work" {
			t.Fatalf("marker = %q", got)
		}
		if e.cfg.Policy().Mentions("yonder") || e.cfg.WorkProfile() != "work" {
			t.Fatal("a fresh install hides the word yonder")
		}
		e.close()
	}
}

type recSender struct{ sent []string }

func (r *recSender) Send(title, body string) error {
	r.sent = append(r.sent, title+": "+body)
	return nil
}

var _ notify.Sender = (*recSender)(nil)

func findingsByName(t *testing.T, e *env) map[string]upgradeFinding {
	t.Helper()
	fs, err := upgradeFindings(e)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]upgradeFinding{}
	for _, f := range fs {
		got[f.Name] = f
	}
	return got
}

func TestUpgradeFindingsNameWhatIsMissing(t *testing.T) {
	home := legacyHome(t)
	e := openExplicit(t, home, "work_profile_name = \"yonder\"\n")
	// A tracked project outside the configured roots.
	out := filepath.Join(t.TempDir(), "elsewhere", "tool")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := projects.Sync(e.db, []projects.Project{{Name: "tool", Path: out, Profile: "private", Track: projects.TrackTracked}}); err != nil {
		t.Fatal(err)
	}
	// A backlog item owned by someone else while owner_handle is unset, and the older lock folder.
	shop := filepath.Join(home, "code", "work", "shop")
	if err := os.MkdirAll(shop, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shop, "BACKLOG.md"), []byte("# Backlog\n\n## Ready\n\n- [ ] T-1 do it @jana p2\n\n## In progress\n\n## In review\n\n## Blocked\n\n## Done\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".cache", "aibrain", "locks"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := findingsByName(t, e)
	if m := got[findingRoots].Message; !strings.HasPrefix(m, "1 tracked project(s)") || !strings.Contains(m, filepath.Dir(out)) {
		t.Errorf("roots finding: %q", m)
	}
	if m := got[findingOwner].Message; !strings.Contains(m, "@jana") {
		t.Errorf("owner finding: %q", m)
	}
	if m := got[findingBatonRepo].Message; !strings.Contains(m, "baton_repo") || strings.Contains(got[findingBatonRepo].Alert, home) {
		t.Errorf("baton_repo finding: %+v", got[findingBatonRepo])
	}
	if m := got[findingLocks].Message; !strings.Contains(m, "brain_lock_dir") {
		t.Errorf("lock finding: %q", m)
	}
	// Nothing that reaches the notifier names a profile, a term, a handle or a path.
	for name, f := range got {
		for _, bad := range []string{"yonder", "jana", home, filepath.Dir(out), "aibrain"} {
			if strings.Contains(strings.ToLower(f.Alert), strings.ToLower(bad)) {
				t.Errorf("%s: alert %q names %q", name, f.Alert, bad)
			}
		}
	}
	// The project is still there and tracked.
	if p, err := projects.Get(e.db, "tool"); err != nil || p.Track != projects.TrackTracked {
		t.Fatalf("tool: %+v %v", p, err)
	}
}

func TestNoFindingsOnAFullyConfiguredInstall(t *testing.T) {
	home := legacyHome(t)
	e := openExplicit(t, home, "work_profile_name = \"yonder\"\nowner_handle = \"jana\"\nbrain_lock_dir = \"~/locks\"\nbaton_repo = \"~/baton\"\n")
	if got := findingsByName(t, e); len(got) != 0 {
		t.Fatalf("findings: %+v", got)
	}
}

// The server role gets one ops alert per finding, once, with the generic text; it clears only when its
// check ran and found nothing.
func TestServerAlertIsGenericDedupedAndCleared(t *testing.T) {
	home := legacyHome(t)
	e := openExplicit(t, home, "work_profile_name = \"yonder\"\nbaton_repo = \"~/baton\"\n")
	out := filepath.Join(t.TempDir(), "elsewhere", "tool")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := projects.Sync(e.db, []projects.Project{{Name: "tool", Path: out, Profile: "private", Track: projects.TrackTracked}}); err != nil {
		t.Fatal(err)
	}
	send := &recSender{}
	svc := alerts.Service{DB: e.db, Send: send, Log: quietLog()}
	reportUpgradeFindings(e, quietLog(), svc, true)
	if len(send.sent) != 1 || !strings.Contains(send.sent[0], "baton doctor") || strings.Contains(strings.ToLower(send.sent[0]), "yonder") || strings.Contains(send.sent[0], out) {
		t.Fatalf("first start sent %v", send.sent)
	}
	reportUpgradeFindings(e, quietLog(), svc, true)
	if len(send.sent) != 1 {
		t.Fatalf("second start sent again: %v", send.sent)
	}
	// Not the server role: logged only.
	send2 := &recSender{}
	reportUpgradeFindings(e, quietLog(), alerts.Service{DB: e.db, Send: send2, Log: quietLog()}, false)
	if len(send2.sent) != 0 {
		t.Fatalf("non-server role sent %v", send2.sent)
	}
	// While the condition holds the alert stays, even if the checks are asked again.
	if active, _ := alerts.Active(e.db); len(active) != 1 || active[0].Name != findingRoots {
		t.Fatalf("active = %+v", active)
	}
	// Fixed: the root is added; the alert clears.
	e.cfg.Roots = append(e.cfg.Roots, config.Root{Path: filepath.Dir(out), Profile: "private"})
	reportUpgradeFindings(e, quietLog(), svc, true)
	if active, _ := alerts.Active(e.db); len(active) != 0 {
		t.Fatalf("alert not cleared: %+v", active)
	}
}

func TestDoctorProbeWarnsAboutAnUpgradedConfig(t *testing.T) {
	home := legacyHome(t)
	writeProfileConfig(t, home, "")
	ok, detail := upgradeProbe()
	if ok || !strings.Contains(detail, "work_profile_name") {
		t.Fatalf("ok %v detail %q", ok, detail)
	}
	writeProfileConfig(t, home, "work_profile_name = \"yonder\"\nowner_handle = \"jana\"\nbrain_lock_dir = \"~/locks\"\nbaton_repo = \"~/baton\"\n")
	e, err := openEnv()
	if err != nil {
		t.Fatal(err)
	}
	e.close()
	if ok, detail := upgradeProbe(); !ok {
		t.Fatalf("named config still warns: %q", detail)
	}
}

// Recent commits all authored under one name that Baton would not use (no [[git.name_rule]]) are reported;
// a matching rule silences it. No project or name is built into the check.
func TestNameRuleCandidates(t *testing.T) {
	home := newHome(t)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	e := openExplicit(t, home, "work_profile_name = \"yonder\"\n[git]\nname = \"Baton Bot\"\nemail = \"bot@example.com\"\n")
	dir := filepath.Join(home, "code", "private", "gamma")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("-c", "user.name=Team X", "-c", "user.email=team@example.com", "commit", "--allow-empty", "-q", "-m", "one")
	if _, err := projects.Sync(e.db, []projects.Project{{Name: "gamma", Path: dir, Profile: "private", Track: projects.TrackTracked, Git: true}}); err != nil {
		t.Fatal(err)
	}
	if got := nameRuleCandidates(e); len(got) != 1 || got[0] != "gamma" {
		t.Fatalf("candidates = %v", got)
	}
	e.cfg.Git.NameRules = []config.GitNameRule{{Match: "gamma", Name: "Team X"}}
	if got := nameRuleCandidates(e); len(got) != 0 {
		t.Fatalf("with a matching rule: %v", got)
	}
}

// A scan never turns a work project into a non-work one: the stored profile stays when a root now says
// otherwise, the doctor line names it, and `baton profile --yes` is the deliberate way.
func TestScanNeverUnhidesAWorkProject(t *testing.T) {
	home := newHome(t)
	writeProfileConfig(t, home, "work_profile_name = \"yonder\"\n")
	e, err := openEnv()
	if err != nil {
		t.Fatal(err)
	}
	// alpha was stored under the work profile "yonder"; the root it sits in carries the profile "work".
	alpha := filepath.Join(home, "code", "work", "alpha")
	if _, err := e.db.Exec(`INSERT INTO projects (id, name, path, profile, track, git) VALUES (?, 'alpha', ?, 'yonder', 1, 1)`, projects.ID(alpha), alpha); err != nil {
		t.Fatal(err)
	}
	if _, err := scan(e); err != nil {
		t.Fatal(err)
	}
	if p, err := projects.Get(e.db, "alpha"); err != nil || p.Profile != "yonder" {
		t.Fatalf("alpha after scan: %+v, %v", p, err)
	}
	if f := findingsByName(t, e)[findingProfiles]; !strings.Contains(f.Message, "alpha") || !strings.Contains(f.Message, "baton profile") || strings.Contains(f.Alert, "alpha") {
		t.Fatalf("finding: %+v", f)
	}
	e.close()
	out := runOK(t, "profile", "alpha", "private")
	if !strings.Contains(out, "would change") || !strings.Contains(out, "stops being a work project") {
		t.Fatalf("dry run: %s", out)
	}
	e, err = openEnv()
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := projects.Get(e.db, "alpha"); p.Profile != "yonder" {
		t.Fatalf("the dry run changed the profile to %q", p.Profile)
	}
	e.close()
	runOK(t, "profile", "alpha", "private", "--yes")
	e, err = openEnv()
	if err != nil {
		t.Fatal(err)
	}
	defer e.close()
	if p, _ := projects.Get(e.db, "alpha"); p.Profile != "private" {
		t.Fatalf("profile = %q", p.Profile)
	}
}

// The Mac's setup problems are computed once and then cached: the exporter asks every few seconds, and
// the checks walk every root and run git. A changed config file or an hour recomputes them, in the
// background (never inside the caller).
func TestUpgradeCacheComputesRarely(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	mtime := now
	var calls int
	var pending []func()
	c := &upgradeCache{
		compute: func() []string { calls++; return []string{fmt.Sprintf("n%d", calls)} },
		now:     func() time.Time { return now },
		mtime:   func() time.Time { return mtime },
		spawn:   func(f func()) { pending = append(pending, f) },
		ttl:     time.Hour,
	}
	c.Warm()
	if calls != 1 {
		t.Fatalf("warm computed %d times", calls)
	}
	for i := 0; i < 200; i++ { // 50 minutes of 15 s exports
		now = now.Add(15 * time.Second)
		if got := c.Names(); len(got) != 1 || got[0] != "n1" {
			t.Fatalf("names = %v", got)
		}
	}
	if calls != 1 || len(pending) != 0 {
		t.Fatalf("calls %d, pending %d within the TTL", calls, len(pending))
	}
	// past the TTL exactly one background refresh is started, however often it is asked meanwhile
	now = now.Add(2 * time.Hour)
	c.Names()
	if len(pending) != 1 {
		t.Fatalf("refresh not started once: %d", len(pending))
	}
	c.Names()
	if len(pending) != 1 {
		t.Fatalf("a second refresh started while one runs: %d", len(pending))
	}
	pending[0]()
	if got := c.Names(); got[0] != "n2" {
		t.Fatalf("after refresh: %v", got)
	}
	// a changed config file triggers a refresh well before the TTL
	pending = pending[:0]
	mtime = mtime.Add(time.Minute)
	c.Names()
	if len(pending) != 1 {
		t.Fatalf("config change did not refresh: %d", len(pending))
	}
	pending[0]()
	if got := c.Names(); got[0] != "n3" {
		t.Fatalf("after config change: %v", got)
	}
	if len(pending) != 1 {
		t.Fatalf("unneeded refresh: %d", len(pending))
	}
}

// The names a Mac may report are the findings this build can produce; the server drops anything else.
func TestSetupNamesMatchTheFindings(t *testing.T) {
	a, b := slices.Clone(allFindingNames), slices.Clone(satellite.SetupNames)
	slices.Sort(a)
	slices.Sort(b)
	if !slices.Equal(a, b) {
		t.Fatalf("findings %v, satellite.SetupNames %v", a, b)
	}
}

// `baton check` runs without Baton's state when the state cannot be opened (a commit is never blocked by
// it), but says why instead of swallowing the refusal.
func TestCheckWarnsWhenTheStateIsRefused(t *testing.T) {
	home := legacyHome(t)
	writeProfileConfig(t, home, "")
	repo := filepath.Join(home, "code", "work", "alpha")
	var b bytes.Buffer
	code := run([]string{"check", "--staged", repo}, &b)
	out := b.String()
	if !strings.Contains(out, "warning: Baton's state is not available") || !strings.Contains(out, "docs/upgrade-0.x.md") {
		t.Fatalf("no warning (exit %d):\n%s", code, out)
	}
	if !strings.Contains(out, "gofmt") && !strings.Contains(out, "ok") && !strings.Contains(out, "skip") {
		t.Fatalf("the check did not run:\n%s", out)
	}
}

// A configured baton_repo, or a default that is a folder, is not a finding.
func TestBatonRepoFindingOnlyWhenItCannotWork(t *testing.T) {
	home := legacyHome(t)
	e := openExplicit(t, home, "work_profile_name = \"yonder\"\n")
	if _, ok := findingsByName(t, e)[findingBatonRepo]; !ok {
		t.Fatal("no finding for a missing default")
	}
	if err := os.MkdirAll(e.cfg.BatonRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := findingsByName(t, e)[findingBatonRepo]; ok {
		t.Fatal("finding although the default is a folder")
	}
	if err := os.Remove(e.cfg.BatonRepo); err != nil {
		t.Fatal(err)
	}
	e2 := openExplicit(t, home, "work_profile_name = \"yonder\"\nbaton_repo = \""+filepath.Join(home, "elsewhere")+"\"\n")
	if _, ok := findingsByName(t, e2)[findingBatonRepo]; ok {
		t.Fatal("finding although baton_repo is set")
	}
}
