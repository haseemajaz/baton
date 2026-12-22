package audit

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/state"
)

func mkfile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// isolateGit keeps the user's global and system git config out of the test.
func isolateGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// gitRepo creates a git repo with a local identity (empty = unset).
func gitRepo(t *testing.T, dir, name, email string) {
	t.Helper()
	isolateGit(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q")
	if name != "" {
		git(t, dir, "config", "user.name", name)
	}
	if email != "" {
		git(t, dir, "config", "user.email", email)
	}
}

// complete fills a project so that only the check under test fires.
func complete(t *testing.T, dir string) {
	t.Helper()
	mkfile(t, filepath.Join(dir, "README.md"), "# x\n")
	mkfile(t, filepath.Join(dir, "AGENTS.md"), "# rules\n")
	mkfile(t, filepath.Join(dir, "main.go"), "package main\n")
	mkfile(t, filepath.Join(dir, "main_test.go"), "package main\n")
}

func project(dir, profile string, gitRepo bool) projects.Project {
	return projects.Project{ID: projects.ID(dir), Path: dir, Name: filepath.Base(dir), Profile: profile, Git: gitRepo}
}

// titles lists proposal titles for failure messages.
func titles(ps []Proposal) []string {
	var out []string
	for _, p := range ps {
		out = append(out, p.Title)
	}
	return out
}

func find(ps []Proposal, fp string) (Proposal, bool) {
	for _, p := range ps {
		if p.FP == fp {
			return p, true
		}
	}
	return Proposal{}, false
}

func noGitleaks(t *testing.T) {
	t.Helper()
	old := gitleaksBin
	gitleaksBin = "baton-test-no-such-gitleaks"
	t.Cleanup(func() { gitleaksBin = old })
}

func TestFP(t *testing.T) {
	tests := []struct{ check, detail, want string }{
		{"a", "b", "dcea6d9c"}, // printf 'a:b' | shasum
	}
	for _, tc := range tests {
		if got := FP(tc.check, tc.detail); got != tc.want {
			t.Errorf("FP(%q,%q) = %q, want %q", tc.check, tc.detail, got, tc.want)
		}
	}
	if FP("tls", "a.go") == FP("tls", "b.go") {
		t.Error("different details give the same fp")
	}
}

func TestNoGitProposal(t *testing.T) {
	noGitleaks(t)
	dir := filepath.Join(t.TempDir(), "plain")
	complete(t, dir)
	ps := Check(project(dir, "private", false), nil)
	p, ok := find(ps, FP("no-git", "project"))
	if !ok {
		t.Fatalf("no no-git proposal: %v", titles(ps))
	}
	if p.Kind != 'D' || p.Priority != 2 || !slices.Equal(p.Tags, []string{"git"}) || p.Status != StatusOpen {
		t.Errorf("proposal = %+v", p)
	}
	if p.Title != "Put plain under local git" {
		t.Errorf("title = %q", p.Title)
	}
	for _, key := range []string{"Context: ", "Options: ", "Recommendation: "} {
		if !strings.Contains(p.Body, "\n"+key) && !strings.HasPrefix(p.Body, key) {
			t.Errorf("body lacks %q:\n%s", key, p.Body)
		}
	}
	if p.ProjectID != projects.ID(dir) {
		t.Errorf("project id = %q", p.ProjectID)
	}
	if len(ps) != 1 {
		t.Errorf("want only the no-git proposal, got %v", titles(ps))
	}
}

// identityRules are example [[audit.identity]] rules: a work address, the
// same address forbidden in private projects, and a team name in one folder.
var identityRules = []config.IdentityRule{
	{Profile: "work", Email: "dev@acme.example.com"},
	{Profile: "private", NotEmail: "dev@acme.example.com"},
	{Profile: "private", PathContains: "/TeamCo", Name: "TeamCo Team"},
}

func TestIdentityRules(t *testing.T) {
	noGitleaks(t)
	tests := []struct {
		name, profile, sub, user, email string
		wantFP                          string // "" = no identity proposal
	}{
		{"work ok", "work", "a", "Alex", "dev@acme.example.com", ""},
		{"work ok case", "work", "a", "Alex", "Dev@Acme.Example.com", ""},
		{"work personal", "work", "a", "Alex", "me@example.com", FP("identity", "email=dev@acme.example.com")},
		{"work unset", "work", "a", "Alex", "", FP("identity", "email=dev@acme.example.com")},
		{"private personal", "private", "a", "Alex", "me@example.com", ""},
		{"private unset", "private", "a", "", "", ""},
		{"private work email", "private", "a", "Alex", "dev@acme.example.com", FP("identity", "email!=acme")},
		{"team ok", "private", "TeamCo/app", "TeamCo Team", "team@example.com", ""},
		{"team wrong name", "private", "TeamCo/app", "Alex", "team@example.com", FP("identity", "name=TeamCo Team")},
		{"other profile", "other", "a", "Alex", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), tc.sub)
			gitRepo(t, dir, tc.user, tc.email)
			complete(t, dir)
			ps := Check(project(dir, tc.profile, true), identityRules)
			var got []Proposal
			for _, p := range ps {
				if slices.Contains(p.Tags, "git") {
					got = append(got, p)
				}
			}
			if tc.wantFP == "" {
				if len(got) != 0 {
					t.Fatalf("unexpected: %v", titles(got))
				}
				return
			}
			if len(got) != 1 || got[0].FP != tc.wantFP {
				t.Fatalf("got %+v, want fp %s", got, tc.wantFP)
			}
			if got[0].Kind != 'T' || got[0].Priority != 2 || !strings.HasPrefix(got[0].Body, "Context: ") {
				t.Errorf("proposal = %+v", got[0])
			}
		})
	}
}

func TestNoTests(t *testing.T) {
	noGitleaks(t)
	tests := []struct {
		name  string
		files map[string]string
		want  bool
	}{
		{"go without tests", map[string]string{"main.go": "package main\n"}, true},
		{"go test", map[string]string{"main.go": "", "pkg/x_test.go": ""}, false},
		{"pytest prefix", map[string]string{"app.py": "", "tests/test_app.py": ""}, false},
		{"pytest suffix", map[string]string{"app.py": "", "app_test.py": ""}, false},
		{"ts test", map[string]string{"src/a.ts": "", "src/a.test.ts": ""}, false},
		{"tsx spec", map[string]string{"src/a.tsx": "", "src/a.spec.tsx": ""}, false},
		{"pester", map[string]string{"run.ps1": "", "run.Tests.ps1": ""}, false},
		{"test only in node_modules", map[string]string{"a.py": "", "node_modules/x/a.test.ts": ""}, true},
		{"no source at all", map[string]string{"notes.txt": "hi"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mkfile(t, filepath.Join(dir, "README.md"), "x")
			mkfile(t, filepath.Join(dir, "CLAUDE.md"), "x")
			for n, b := range tc.files {
				mkfile(t, filepath.Join(dir, n), b)
			}
			ps := Check(project(dir, "private", true), nil)
			p, got := find(ps, FP("no-tests", "project"))
			if got != tc.want {
				t.Fatalf("no-tests = %v, want %v (%v)", got, tc.want, titles(ps))
			}
			if got && (p.Kind != 'T' || p.Priority != 2 || !slices.Equal(p.Tags, []string{"quality"})) {
				t.Errorf("proposal = %+v", p)
			}
		})
	}
}

func TestDocsChecks(t *testing.T) {
	noGitleaks(t)
	tests := []struct {
		name         string
		files        []string
		readme, agnt bool
	}{
		{"none", nil, true, true},
		{"readme lower", []string{"readme.md"}, false, true},
		{"readme rst + claude", []string{"README.rst", "CLAUDE.md"}, false, false},
		{"agents only", []string{"AGENTS.md"}, true, false},
		{"nested readme does not count", []string{"docs/README.md"}, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range tc.files {
				mkfile(t, filepath.Join(dir, f), "x")
			}
			ps := Check(project(dir, "private", true), nil)
			if _, ok := find(ps, FP("no-readme", "project")); ok != tc.readme {
				t.Errorf("readme proposal = %v, want %v", ok, tc.readme)
			}
			if _, ok := find(ps, FP("no-agents", "project")); ok != tc.agnt {
				t.Errorf("agents proposal = %v, want %v", ok, tc.agnt)
			}
			for _, p := range ps {
				if slices.Contains(p.Tags, "docs") && (p.Priority != 3 || p.Kind != 'T') {
					t.Errorf("docs proposal = %+v", p)
				}
			}
		})
	}
}

func TestUnpinnedRequirements(t *testing.T) {
	noGitleaks(t)
	tests := []struct {
		name   string
		files  map[string]string
		wantFP []string
	}{
		{"pinned", map[string]string{"requirements.txt": "# c\nrequests==2.32.0\n\n-r base.txt\nflask==3.0 ; python_version>'3'\n"}, nil},
		{"unpinned", map[string]string{"requirements.txt": "requests==2.32.0\nflask>=3\n"}, []string{FP("py-lock", ".")}},
		{"one of two unpinned", map[string]string{"requirements.txt": "a==1\n", "requirements-dev.txt": "pytest\n"}, []string{FP("py-lock", ".")}},
		{"hash continuation", map[string]string{"requirements.txt": "a==1 \\\n    --hash=sha256:abc\n"}, nil},
		{"uv lock", map[string]string{"pyproject.toml": "[project]\ndependencies=['x']\n", "uv.lock": ""}, nil},
		{"poetry lock", map[string]string{"requirements.txt": "x\n", "poetry.lock": ""}, nil},
		{"pyproject no lock", map[string]string{"pyproject.toml": "[project]\ndependencies=['x']\n"}, []string{FP("py-lock", ".")}},
		{"pyproject without deps", map[string]string{"pyproject.toml": "[tool.ruff]\nline-length=100\n"}, nil},
		{"subdir unpinned", map[string]string{"backend/requirements.txt": "x\n"}, []string{FP("py-lock", "backend")}},
		{"workspace root lock", map[string]string{"uv.lock": "", "pkg/a/pyproject.toml": "[project]\ndependencies=['x']\n"}, nil},
		{"node no lock", map[string]string{"package.json": `{"dependencies":{"x":"1"}}`}, []string{FP("node-lock", ".")}},
		{"node lock", map[string]string{"package.json": `{"devDependencies":{"x":"1"}}`, "package-lock.json": "{}"}, nil},
		{"node pnpm", map[string]string{"web/package.json": `{"dependencies":{"x":"1"}}`, "web/pnpm-lock.yaml": ""}, nil},
		{"node no deps", map[string]string{"package.json": `{"name":"x"}`}, nil},
		{"node in node_modules", map[string]string{"node_modules/x/package.json": `{"dependencies":{"y":"1"}}`}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			complete(t, dir)
			for n, b := range tc.files {
				mkfile(t, filepath.Join(dir, n), b)
			}
			ps := Check(project(dir, "private", true), nil)
			var got []string
			for _, p := range ps {
				if slices.Contains(p.Tags, "deps") {
					got = append(got, p.FP)
					if p.Kind != 'T' || p.Priority != 2 {
						t.Errorf("deps proposal = %+v", p)
					}
				}
			}
			slices.Sort(got)
			want := slices.Clone(tc.wantFP)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("deps fps = %v, want %v (%v)", got, want, titles(ps))
			}
		})
	}
}

func TestTLSFinding(t *testing.T) {
	noGitleaks(t)
	dir := t.TempDir()
	complete(t, dir)
	mkfile(t, filepath.Join(dir, "client.go"), "package main\n\nvar c = tls.Config{InsecureSkipVerify: true}\n")                     // baton:allow-tls
	mkfile(t, filepath.Join(dir, "py", "a.py"), "import requests\nrequests.get(u, verify=False)\nctx.verify_mode = ssl.CERT_NONE\n") // baton:allow-tls
	mkfile(t, filepath.Join(dir, "ok.py"), "requests.get(u, verify=False)  # baton:allow-tls\n")
	mkfile(t, filepath.Join(dir, "node_modules", "x", "i.js"), "new https.Agent({ rejectUnauthorized: false })\n") // baton:allow-tls
	big := strings.Repeat("x", 2<<20) + "\nverify=False\n"                                                         // baton:allow-tls
	mkfile(t, filepath.Join(dir, "big.py"), big)
	mkfile(t, filepath.Join(dir, "bin.dat"), "\x00\x01NODE_TLS_REJECT_UNAUTHORIZED=0\n") // baton:allow-tls

	ps := Check(project(dir, "work", false), nil)
	var got []string
	for _, p := range ps {
		if !slices.Contains(p.Tags, "security") {
			continue
		}
		got = append(got, p.FP)
		if p.Kind != 'T' || p.Priority != 1 {
			t.Errorf("tls proposal = %+v", p)
		}
	}
	slices.Sort(got)
	want := []string{FP("tls", "client.go"), FP("tls", "py/a.py")}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("tls fps = %v, want %v (%v)", got, want, titles(ps))
	}
	p, _ := find(ps, FP("tls", "py/a.py"))
	if p.Title != "Re-enable TLS verification in py/a.py" || !strings.Contains(p.Body, "lines 2, 3") {
		t.Errorf("proposal = %+v", p)
	}
}

func TestTLSPatternsMatch(t *testing.T) {
	lines := []string{
		"tls.Config{InsecureSkipVerify:true}",                                      // baton:allow-tls
		"new https.Agent({ rejectUnauthorized: false })",                           // baton:allow-tls
		"Invoke-WebRequest $u -SkipCertificateCheck",                               // baton:allow-tls
		"requests.get(u, verify = False)",                                          // baton:allow-tls
		"ctx.verify_mode = ssl.CERT_NONE",                                          // baton:allow-tls
		"[Net.ServicePointManager]::ServerCertificateValidationCallback = {$true}", // baton:allow-tls
		"export NODE_TLS_REJECT_UNAUTHORIZED='0'",                                  // baton:allow-tls
		"ctx = ssl._create_unverified_context()",                                   // baton:allow-tls
	}
	for _, l := range lines {
		if !tlsLine(l) {
			t.Errorf("not matched: %s", l)
		}
	}
	for _, l := range []string{"verify=True", "InsecureSkipVerify: false", "x := 1", "requests.get(u, verify=False) # baton:allow-tls"} {
		if tlsLine(l) {
			t.Errorf("matched: %s", l)
		}
	}
}

func TestTLSSkipsProse(t *testing.T) {
	dir := t.TempDir()
	line := "use `InsecureSkipVerify: true` never\n" // baton:allow-tls
	for _, f := range []string{"STANDARDS.md", "change.diff"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(line), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p := projects.Project{ID: "p", Path: dir, Name: "p"}
	for _, pr := range Check(p, nil) {
		if strings.HasPrefix(pr.Title, "Re-enable TLS") {
			t.Fatalf("prose flagged: %s", pr.Title)
		}
	}
}

func TestGitignoredSkipped(t *testing.T) {
	noGitleaks(t)
	dir := filepath.Join(t.TempDir(), "r")
	gitRepo(t, dir, "The owner", "me@example.com")
	complete(t, dir)
	mkfile(t, filepath.Join(dir, ".gitignore"), "gen/\n*.local.py\n")
	mkfile(t, filepath.Join(dir, "gen", "client.py"), "verify=False\n") // baton:allow-tls
	mkfile(t, filepath.Join(dir, "x.local.py"), "verify=False\n")       // baton:allow-tls
	mkfile(t, filepath.Join(dir, "gen", "requirements.txt"), "x\n")
	ps := Check(project(dir, "private", true), nil)
	if len(ps) != 0 {
		t.Fatalf("ignored files produced proposals: %v", titles(ps))
	}
}

func TestGitleaksFinding(t *testing.T) {
	if _, err := exec.LookPath("gitleaks"); err != nil {
		t.Skip("gitleaks not installed")
	}
	dir := t.TempDir()
	complete(t, dir)
	// Built at runtime so this file holds no literal secret.
	key := "AKIA" + "IOSFODNN7" + "REALKEY"
	mkfile(t, filepath.Join(dir, "conf", "creds.txt"), "aws_access_key_id = "+key+"\n")
	mkfile(t, filepath.Join(dir, "node_modules", "x", "creds.txt"), "aws_access_key_id = "+key+"\n")
	mkfile(t, filepath.Join(dir, "build", "creds.txt"), "aws_access_key_id = "+key+"\n")
	ps := Check(project(dir, "private", false), nil)
	var got []Proposal
	for _, p := range ps {
		if p.Kind == 'D' && slices.Contains(p.Tags, "security") {
			got = append(got, p)
		}
	}
	if len(got) != 1 {
		t.Fatalf("gitleaks proposals = %+v", got)
	}
	p := got[0]
	if p.FP != FP("gitleaks", "conf/creds.txt") || p.Priority != 1 || p.Title != "Move secret out of conf/creds.txt" {
		t.Errorf("proposal = %+v", p)
	}
	if strings.Contains(p.Body, key) || strings.Contains(p.Body, "IOSFODNN7") {
		t.Errorf("body leaks the secret:\n%s", p.Body)
	}
	if !strings.Contains(p.Body, "aws-access-token") || !strings.Contains(p.Body, "Recommendation: ") {
		t.Errorf("body = %s", p.Body)
	}
}

func TestGitleaksAbsentSkipped(t *testing.T) {
	noGitleaks(t)
	dir := t.TempDir()
	complete(t, dir)
	mkfile(t, filepath.Join(dir, "creds.txt"), "aws_access_key_id = "+"AKIA"+"IOSFODNN7"+"REALKEY\n")
	if ps := Check(project(dir, "private", true), nil); len(ps) != 0 {
		t.Fatalf("proposals without gitleaks: %v", titles(ps))
	}
}

func openDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func status(t *testing.T, db *state.DB, id int64) string {
	t.Helper()
	var s string
	if err := db.QueryRow(`SELECT status FROM proposals WHERE id = ?`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSaveDeduplicatesDismissed(t *testing.T) {
	db := openDB(t)
	a := Proposal{ProjectID: "p1", FP: "aaaaaaaa", Kind: 'T', Title: "A", Priority: 2, Tags: []string{"deps"}}
	b := Proposal{ProjectID: "p1", FP: "bbbbbbbb", Kind: 'D', Title: "B", Body: "Context: c", Priority: 1}
	n, err := Save(db, []Proposal{a, b, a})
	if err != nil || n != 2 {
		t.Fatalf("Save = %d, %v", n, err)
	}
	open, err := ListOpen(db, "p1")
	if err != nil || len(open) != 2 {
		t.Fatalf("ListOpen = %v, %v", open, err)
	}
	if open[0].Title != "B" || open[1].Title != "A" { // priority order
		t.Errorf("order = %v", titles(open))
	}
	if !slices.Equal(open[1].Tags, []string{"deps"}) || open[1].Kind != 'T' || open[1].Status != StatusOpen {
		t.Errorf("round trip = %+v", open[1])
	}
	if err := Dismiss(db, open[1].ID); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		in   []Proposal
		want int
	}{
		{"dismissed fp", []Proposal{a}, 0},
		{"open fp", []Proposal{b}, 0},
		{"same fp other project", []Proposal{{ProjectID: "p2", FP: "aaaaaaaa", Kind: 'T', Title: "A"}}, 1},
		{"nothing", nil, 0},
	}
	for _, tc := range tests {
		n, err := Save(db, tc.in)
		if err != nil || n != tc.want {
			t.Errorf("%s: Save = %d, %v; want %d", tc.name, n, err, tc.want)
		}
	}
	open, _ = ListOpen(db, "p1")
	if len(open) != 1 || open[0].FP != "bbbbbbbb" {
		t.Errorf("open after dismiss = %+v", open)
	}
	all, _ := ListOpen(db, "")
	if len(all) != 2 {
		t.Errorf("ListOpen(all) = %d", len(all))
	}
}

func TestDismissErrors(t *testing.T) {
	db := openDB(t)
	if err := Dismiss(db, 999); err == nil {
		t.Error("dismiss of unknown id succeeded")
	}
	if err := Propose(db, "p", "cccccccc", "T", "C", "", 3, "x"); err != nil {
		t.Fatal(err)
	}
	ps, _ := ListOpen(db, "p")
	if err := Dismiss(db, ps[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := Dismiss(db, ps[0].ID); err != nil {
		t.Errorf("second dismiss: %v", err)
	}
	if _, err := Accept(db, ps[0].ID); err == nil {
		t.Error("accept of dismissed proposal succeeded")
	}
}

func TestPropose(t *testing.T) {
	db := openDB(t)
	tests := []struct {
		name, kind string
		wantErr    bool
	}{
		{"task", "T", false},
		{"decision", "D", false},
		{"bad kind", "X", true},
	}
	for i, tc := range tests {
		err := Propose(db, "p", FP("t", tc.name), tc.kind, "Install golangci-lint", "Context: missing", i+1, "quality", "#gate")
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: err = %v", tc.name, err)
		}
	}
	// repeating is a no-op
	if err := Propose(db, "p", FP("t", "task"), "T", "x", "", 1); err != nil {
		t.Fatal(err)
	}
	ps, _ := ListOpen(db, "p")
	if len(ps) != 2 {
		t.Fatalf("open = %+v", ps)
	}
	if !slices.Equal(ps[0].Tags, []string{"quality", "gate"}) {
		t.Errorf("tags = %v", ps[0].Tags)
	}
}

func registered(t *testing.T, db *state.DB, dir string) string {
	t.Helper()
	p := project(dir, "private", true)
	if _, err := projects.Sync(db, []projects.Project{p}); err != nil {
		t.Fatal(err)
	}
	return p.ID
}

func TestAcceptWritesBacklog(t *testing.T) {
	tests := []struct {
		name       string
		p          Proposal
		wantID     string
		wantStatus backlog.Status
		wantNotes  []backlog.Note
	}{
		{
			name: "decision",
			p: Proposal{FP: FP("no-git", "project"), Kind: 'D', Title: "Put x under local git", Priority: 2, Tags: []string{"git"},
				Body: "Context: no repo.\nOptions: (a) init; (b) ignore.\nRecommendation: (a)."},
			wantID: "D-1", wantStatus: backlog.NeedsDecision,
			wantNotes: []backlog.Note{{Key: "Context", Text: "no repo."}, {Key: "Options", Text: "(a) init; (b) ignore."}, {Key: "Recommendation", Text: "(a)."}},
		},
		{
			name:   "task",
			p:      Proposal{FP: FP("tls", "a.go"), Kind: 'T', Title: "Re-enable TLS verification in a.go", Priority: 1, Tags: []string{"security"}, Body: "Context: line 3."},
			wantID: "T-1", wantStatus: backlog.Ready,
			wantNotes: []backlog.Note{{Key: "Context", Text: "line 3."}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := openDB(t)
			dir := t.TempDir()
			tc.p.ProjectID = registered(t, db, dir)
			if _, err := Save(db, []Proposal{tc.p}); err != nil {
				t.Fatal(err)
			}
			ps, _ := ListOpen(db, tc.p.ProjectID)
			id, err := Accept(db, ps[0].ID)
			if err != nil || id != tc.wantID {
				t.Fatalf("Accept = %q, %v", id, err)
			}
			d, err := backlog.OpenStore(dir).Load()
			if err != nil {
				t.Fatal(err)
			}
			it := d.Find(id)
			if it == nil {
				t.Fatalf("item %s missing:\n%s", id, d.Bytes())
			}
			if it.FP != tc.p.FP || it.Status != tc.wantStatus || it.Priority != tc.p.Priority || !slices.Equal(it.Tags, tc.p.Tags) || it.Title != tc.p.Title {
				t.Errorf("item = %+v", it)
			}
			if !slices.Equal(it.Notes, tc.wantNotes) {
				t.Errorf("notes = %+v", it.Notes)
			}
			if status(t, db, ps[0].ID) != StatusAccepted {
				t.Error("proposal not accepted")
			}
			if open, _ := ListOpen(db, tc.p.ProjectID); len(open) != 0 {
				t.Errorf("still open: %+v", open)
			}
			// Accepting again returns the same item and writes nothing new.
			id2, err := Accept(db, ps[0].ID)
			if err != nil || id2 != id {
				t.Errorf("re-accept = %q, %v", id2, err)
			}
			if d2, _ := backlog.OpenStore(dir).Load(); len(d2.Items()) != 1 {
				t.Errorf("items after re-accept = %d", len(d2.Items()))
			}
		})
	}
}

func TestAcceptExistingFPNoDuplicate(t *testing.T) {
	db := openDB(t)
	dir := t.TempDir()
	fp := FP("no-readme", "project")
	mkfile(t, filepath.Join(dir, "BACKLOG.md"), "# Backlog\n\n## Ready\n- [ ] T-4 Add a README p3 #docs fp:"+fp+"\n")
	pid := registered(t, db, dir)
	if err := Propose(db, pid, fp, "T", "Add a README to x", "Context: none.", 3, "docs"); err != nil {
		t.Fatal(err)
	}
	ps, _ := ListOpen(db, pid)
	before, _ := os.ReadFile(filepath.Join(dir, "BACKLOG.md"))
	id, err := Accept(db, ps[0].ID)
	if err != nil || id != "T-4" {
		t.Fatalf("Accept = %q, %v", id, err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "BACKLOG.md"))
	if string(before) != string(after) {
		t.Errorf("BACKLOG.md changed:\n%s", after)
	}
	if status(t, db, ps[0].ID) != StatusAccepted {
		t.Error("not accepted")
	}
}

func TestAcceptUnknown(t *testing.T) {
	db := openDB(t)
	if _, err := Accept(db, 42); err == nil {
		t.Error("accept unknown id succeeded")
	}
	if err := Propose(db, "nosuchproject", "dddddddd", "T", "x", "", 2); err != nil {
		t.Fatal(err)
	}
	ps, _ := ListOpen(db, "nosuchproject")
	if _, err := Accept(db, ps[0].ID); err == nil {
		t.Error("accept for unregistered project succeeded")
	}
	if status(t, db, ps[0].ID) != StatusOpen {
		t.Error("status changed after failed accept")
	}
}

// TestDomainLabel keeps the not_email fingerprint stable: proposals made
// before the rules became config keep their fingerprints.
func TestDomainLabel(t *testing.T) {
	for in, want := range map[string]string{
		"dev@acme.example.com": "acme", "A@B.C": "b", "nodomain": "nodomain", "x@": "x@",
	} {
		if got := domainLabel(in); got != want {
			t.Errorf("domainLabel(%q) = %q, want %q", in, got, want)
		}
	}
}

// With no [[audit.identity]] rules (an upgraded installation that has not written any yet) the audit
// raises no identity proposal for any repo, whatever its user.name and user.email: nothing is checked, so
// nothing fails.
func TestNoIdentityRulesNoIdentityProposals(t *testing.T) {
	noGitleaks(t)
	for _, tc := range []struct{ profile, user, email string }{
		{"private", "Alex", "dev@acme.example.com"}, {"work", "Alex", "me@example.com"}, {"work", "", ""},
	} {
		dir := filepath.Join(t.TempDir(), "TeamCo", "app")
		gitRepo(t, dir, tc.user, tc.email)
		complete(t, dir)
		for _, rules := range [][]config.IdentityRule{nil, {}} {
			for _, p := range Check(project(dir, tc.profile, true), rules) {
				if strings.Contains(p.FP, "identity") {
					t.Errorf("%+v: unexpected identity proposal %+v", tc, p)
				}
			}
		}
	}
}
