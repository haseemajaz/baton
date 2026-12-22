package demo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/state"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func prepare(t *testing.T, db *state.DB, roots []config.Root, dir string) Result {
	t.Helper()
	res, err := Prepare(db, roots, dir)
	if err != nil {
		t.Fatalf("Prepare(%s): %v", dir, err)
	}
	return res
}

func refused(t *testing.T, db *state.DB, roots []config.Root, dir string, want ...string) {
	t.Helper()
	_, err := Prepare(db, roots, dir)
	if err == nil {
		t.Fatalf("Prepare(%s) was accepted", dir)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error lacks %q: %v", w, err)
		}
	}
}

func TestPrepareCreatesAndRegisters(t *testing.T) {
	db := newDB(t)
	dir := filepath.Join(t.TempDir(), "sample")
	res := prepare(t, db, nil, dir)
	if !res.Created || res.Existing != nil {
		t.Fatalf("result %+v", res)
	}
	for _, f := range []string{"BACKLOG.md", "README.md", "textstats.py", "test_textstats.py", ".gitignore", Marker} {
		if _, err := os.Stat(filepath.Join(res.Dir, f)); err != nil {
			t.Errorf("missing %s: %v", f, err)
		}
	}
	if got := gitIn(t, res.Dir, "log", "--format=%an <%ae>|%s"); got != "Baton Demo <demo@baton.invalid>|Initial sample project" {
		t.Errorf("log: %q", got)
	}
	if got := gitIn(t, res.Dir, "status", "--porcelain"); got != "" {
		t.Errorf("tree not clean: %q", got)
	}
	if got := gitIn(t, res.Dir, "branch", "--show-current"); got != "main" {
		t.Errorf("branch %q", got)
	}
	tr := projects.TrackTracked
	list, err := projects.List(db, projects.Filter{Track: &tr})
	if err != nil || len(list) != 1 || list[0].Name != Name || !list[0].Git || list[0].Path != res.Dir {
		t.Fatalf("tracked: %+v %v", list, err)
	}
}

// The demo must show the whole board and must never start an agent by itself: the dispatcher
// starts Ready items owned by @agent only.
func TestSampleBacklog(t *testing.T) {
	dir := prepare(t, newDB(t), nil, filepath.Join(t.TempDir(), "sample")).Dir
	doc, err := backlog.OpenStore(dir).Load()
	if err != nil {
		t.Fatal(err)
	}
	count := map[backlog.Status]int{}
	for _, it := range doc.Items() {
		count[it.Status]++
		if it.Status == backlog.Ready && it.Owner == "agent" {
			t.Errorf("%s is Ready and owned by @agent: the dispatcher would start it", it.ID)
		}
		if it.Status == backlog.Done && it.Kind == backlog.KindTask && !hasNote(it, backlog.KeyEvidence) {
			t.Errorf("%s is Done without Evidence", it.ID)
		}
		if it.Kind == backlog.KindDecision && it.Status == backlog.NeedsDecision {
			for _, k := range []string{backlog.KeyContext, backlog.KeyOptions, backlog.KeyRecommendation} {
				if !hasNote(it, k) {
					t.Errorf("%s lacks %s", it.ID, k)
				}
			}
		}
	}
	for _, s := range []backlog.Status{backlog.NeedsDecision, backlog.Ready, backlog.InProgress, backlog.Blocked, backlog.Done} {
		if count[s] == 0 {
			t.Errorf("section %s is empty", s)
		}
	}
}

func hasNote(it *backlog.Item, key string) bool {
	for _, n := range it.Notes {
		if n.Key == key {
			return true
		}
	}
	return false
}

func TestSampleFolderIsKeptAndNotOverwritten(t *testing.T) {
	db := newDB(t)
	dir := filepath.Join(t.TempDir(), "sample")
	first := prepare(t, db, nil, dir)
	edited := filepath.Join(first.Dir, "BACKLOG.md")
	if err := os.WriteFile(edited, []byte("# Backlog\n\n## Ready\n- [ ] T-9 mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	second := prepare(t, db, nil, dir)
	if second.Created || second.Existing == nil || second.Existing.Name != Name {
		t.Fatalf("second run: %+v", second)
	}
	if b, _ := os.ReadFile(edited); !strings.Contains(string(b), "T-9 mine") {
		t.Error("an existing sample project was overwritten")
	}
	all, _ := projects.List(db, projects.Filter{})
	if len(all) != 1 {
		t.Fatalf("registered twice: %+v", all)
	}
}

// A registry entry of the sample is left exactly as it is, an ignored one included.
func TestRegisteredSampleIsNeverRewrittenOrRetracked(t *testing.T) {
	db := newDB(t)
	dir := filepath.Join(t.TempDir(), "sample")
	res := prepare(t, db, nil, dir)
	id := projects.ID(res.Dir)
	if err := projects.SetTrack(db, id, projects.TrackIgnored); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE projects SET profile = 'mine' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	again := prepare(t, db, nil, dir)
	if again.Existing == nil || again.Existing.Track != projects.TrackIgnored {
		t.Fatalf("result %+v", again)
	}
	p, err := projects.Get(db, id)
	if err != nil || p.Track != projects.TrackIgnored || p.Profile != "mine" {
		t.Fatalf("entry changed: %+v %v", p, err)
	}
}

func TestPrepareRefusesFoldersThatAreNotTheSample(t *testing.T) {
	db := newDB(t)
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	refused(t, db, nil, other, "--dir")
	if b, _ := os.ReadFile(filepath.Join(other, "notes.txt")); string(b) != "x" {
		t.Error("foreign file changed")
	}

	// The old three-file test is not enough: a folder that merely looks like the sample is not it.
	look := t.TempDir()
	for _, f := range []string{"BACKLOG.md", "textstats.py"} {
		if err := os.WriteFile(filepath.Join(look, f), []byte("mine\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(look, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	refused(t, db, nil, look, "not empty")
	// A marker without a repository, or with another text, is not the sample either.
	for body, git := range map[string]bool{"baton-demo 1\n": false, "something else\n": true} {
		d := t.TempDir()
		if err := os.WriteFile(filepath.Join(d, Marker), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if git {
			if err := os.Mkdir(filepath.Join(d, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		refused(t, db, nil, d, "not empty")
	}
	if all, _ := projects.List(db, projects.Filter{}); len(all) != 0 {
		t.Errorf("a refused folder was registered: %+v", all)
	}
}

func TestPrepareRefusesASymbolicLink(t *testing.T) {
	db := newDB(t)
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	refused(t, db, nil, link, "symbolic link")
	if entries, _ := os.ReadDir(real); len(entries) != 0 {
		t.Errorf("the link target was written: %v", entries)
	}
	// A link in the parent path is resolved: the sample lands, and is registered, at the real place.
	res := prepare(t, db, nil, filepath.Join(link, "sample"))
	if res.Dir != filepath.Join(resolveExisting(base), "real", "sample") {
		t.Errorf("registered through the link: %s", res.Dir)
	}
}

func TestPrepareRefusesFoldersUnderARoot(t *testing.T) {
	db := newDB(t)
	root := t.TempDir()
	roots := []config.Root{{Path: root, Profile: "private"}}
	refused(t, db, roots, filepath.Join(root, "baton-demo"), "inside the configured root", "--dir")
	refused(t, db, roots, root, "inside the configured root")
	// A root reached through a link, and a "~" root, count too.
	link := filepath.Join(t.TempDir(), "rootlink")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	refused(t, db, []config.Root{{Path: link}}, filepath.Join(root, "x"), "inside the configured root")
	// A sibling that only shares a name prefix is outside.
	prepare(t, db, roots, root+"-other/sample")
}

func TestPrepareRefusesAFolderOfARegisteredProject(t *testing.T) {
	db := newDB(t)
	repo := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := projects.Project{ID: projects.ID(repo), Path: repo, Name: "proj", Profile: "private", Track: projects.TrackTracked}
	if _, err := projects.Sync(db, []projects.Project{p}); err != nil {
		t.Fatal(err)
	}
	refused(t, db, nil, repo, "already belongs to the project proj")
	refused(t, db, nil, filepath.Join(repo, "sub"), "already belongs to the project proj")
	got, err := projects.Get(db, p.ID)
	if err != nil || got.Name != "proj" || got.Profile != "private" {
		t.Fatalf("the registered project changed: %+v %v", got, err)
	}
}

func TestPrepareRefusesASecondProjectNamedLikeTheSample(t *testing.T) {
	db := newDB(t)
	first := prepare(t, db, nil, filepath.Join(t.TempDir(), "one"))
	refused(t, db, nil, filepath.Join(t.TempDir(), "two"), "already registered at "+first.Dir, "baton demo --dir "+first.Dir)
	// Another project that happens to carry the name elsewhere is no different.
	db2 := newDB(t)
	elsewhere := filepath.Join(t.TempDir(), "x")
	if _, err := projects.Sync(db2, []projects.Project{{ID: projects.ID(elsewhere), Path: elsewhere, Name: Name, Track: projects.TrackTracked}}); err != nil {
		t.Fatal(err)
	}
	refused(t, db2, nil, filepath.Join(t.TempDir(), "two"), "already registered")
}
