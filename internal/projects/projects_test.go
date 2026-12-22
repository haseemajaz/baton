package projects

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"baton/internal/config"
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

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func gitInit(t *testing.T, dir string, remote bool) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	mkdir(t, dir)
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	if remote {
		run("remote", "add", "origin", "https://example.invalid/r.git")
	}
}

// tree builds two roots and returns the config pointing at them.
func tree(t *testing.T) config.Config {
	t.Helper()
	base := t.TempDir()
	r1 := filepath.Join(base, "work")
	r2 := filepath.Join(base, "priv")

	gitInit(t, filepath.Join(r1, "repoA"), false)
	mkfile(t, filepath.Join(r1, "repoA", "package.json"), "{}")
	gitInit(t, filepath.Join(r1, "repoA", "vendor", "inner"), false) // nested git, not descended
	mkfile(t, filepath.Join(r1, "repoA", "sub", "go.mod"), "module x")
	mkfile(t, filepath.Join(r1, "container", "sub", "go.mod"), "module sub")                 // depth 2
	mkfile(t, filepath.Join(r1, "container", "l2", "l3", "pyproject.toml"), "")              // depth 3
	mkfile(t, filepath.Join(r1, "container", "deep", "a", "b", "go.mod"), "module too_deep") // depth 4
	mkfile(t, filepath.Join(r1, "container", "scriptsub", "x.sh"), "#!/bin/sh")              // scripts below root level: no
	mkfile(t, filepath.Join(r1, "container", "App", "App.sln"), "")                          // glob manifest
	mkfile(t, filepath.Join(r1, "scripts", "run.ps1"), "Write-Host hi")                      // script folder
	mkfile(t, filepath.Join(r1, "gitfile", ".git"), "gitdir: /nonexistent/worktree")         // .git file
	mkfile(t, filepath.Join(r1, "scratch", "pyproject.toml"), "")                            // excluded, project-shaped
	mkfile(t, filepath.Join(r1, "scratch", "nested", "go.mod"), "")                          // never descended
	mkfile(t, filepath.Join(r1, "foo-backup-1", "go.mod"), "")                               // excluded by glob
	mkfile(t, filepath.Join(r1, "test", "readme.txt"), "")                                   // excluded, not project-shaped
	mkfile(t, filepath.Join(r1, "x.zip"), "zip")                                             // file, never a project
	mkfile(t, filepath.Join(r1, ".hidden", "go.mod"), "")                                    // hidden
	mkfile(t, filepath.Join(r1, "node_modules", "pkg", "package.json"), "{}")                // node_modules
	mkfile(t, filepath.Join(r1, "container", "node_modules", "pkg", "package.json"), "{}")   // nested node_modules
	mkdir(t, filepath.Join(r1, "empty"))
	mkfile(t, filepath.Join(r1, "loose.py"), "") // file at root level: not a project

	gitInit(t, filepath.Join(r2, "repoB"), true)
	mkfile(t, filepath.Join(r2, "experiments", "notes-lab", "requirements.txt"), "")
	mkfile(t, filepath.Join(r2, "gradle", "build.gradle.kts"), "")

	cfg := config.Default()
	cfg.Excludes = append(cfg.Excludes, "scratch") // a configured exclude
	cfg.Roots = []config.Root{{Path: r1, Profile: "work"}, {Path: r2, Profile: "private"}, {Path: filepath.Join(base, "missing"), Profile: "x"}}
	return cfg
}

func byName(ps []Project) map[string]Project {
	m := map[string]Project{}
	for _, p := range ps {
		m[p.Profile+":"+p.Name] = p
	}
	return m
}

func TestDiscoverGitAndManifest(t *testing.T) {
	cfg := tree(t)
	got, err := Discover(cfg)
	if err != nil {
		t.Fatal(err)
	}
	m := byName(got)

	type want struct {
		git, remote bool
		track       int
		manifests   []string
	}
	cases := map[string]want{
		"work:repoA":                    {git: true, manifests: []string{"package.json"}},
		"work:container/sub":            {manifests: []string{"go.mod"}},
		"work:container/l2/l3":          {manifests: []string{"pyproject.toml"}},
		"work:container/App":            {manifests: []string{"App.sln"}},
		"work:scripts":                  {},
		"work:gitfile":                  {git: true},
		"work:scratch":                  {track: TrackIgnored, manifests: []string{"pyproject.toml"}},
		"work:foo-backup-1":             {track: TrackIgnored, manifests: []string{"go.mod"}},
		"private:repoB":                 {git: true, remote: true},
		"private:experiments/notes-lab": {manifests: []string{"requirements.txt"}},
		"private:gradle":                {manifests: []string{"build.gradle.kts"}},
	}
	for name, w := range cases {
		p, ok := m[name]
		if !ok {
			t.Errorf("missing project %s", name)
			continue
		}
		if p.Git != w.git || p.Remote != w.remote || p.Track != w.track {
			t.Errorf("%s: git=%v remote=%v track=%d, want %v %v %d", name, p.Git, p.Remote, p.Track, w.git, w.remote, w.track)
		}
		if !slices.Equal(p.Manifests, w.manifests) {
			t.Errorf("%s: manifests %v, want %v", name, p.Manifests, w.manifests)
		}
		if p.ID != ID(p.Path) || len(p.ID) != 10 {
			t.Errorf("%s: bad id %q", name, p.ID)
		}
		if !filepath.IsAbs(p.Path) {
			t.Errorf("%s: path not absolute: %s", name, p.Path)
		}
	}
	if len(got) != len(cases) {
		names := make([]string, 0, len(got))
		for _, p := range got {
			names = append(names, p.Profile+":"+p.Name)
		}
		t.Errorf("got %d projects %v, want %d", len(got), names, len(cases))
	}
}

func TestNestedGitNotDescended(t *testing.T) {
	cfg := tree(t)
	got, err := Discover(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range got {
		switch p.Name {
		case "repoA/vendor/inner", "repoA/sub", "scratch/nested", "container/deep/a/b", "container/scriptsub",
			".hidden", "node_modules/pkg", "container/node_modules/pkg", "test", "empty", "x.zip":
			t.Errorf("unexpected project %s", p.Name)
		}
	}
}

func TestExcludeGlobs(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"scratch", true},
		{"x.tgz", true},
		{"foo-backup-2026", true},
		{"mobileapp.baseline-2026-11-09", true},
		{"node_modules", true},
		{".git", true},
		{".venv", true},
		{"repo", false},
		{"testing", false},
	}
	ex := append(append([]string(nil), config.DefaultExcludes...), "scratch")
	for _, c := range cases {
		if got := excluded(c.name, ex) || alwaysSkipped(c.name); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func openDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func proj(path, name, profile string, track int) Project {
	return Project{ID: ID(path), Path: path, Name: name, Profile: profile, Track: track}
}

func TestSyncKeepsTrackState(t *testing.T) {
	db := openDB(t)
	a := proj("/r/a", "a", "work", TrackNew)
	b := proj("/r/b", "b", "work", TrackNew)
	h := proj("/r/scratch", "scratch", "work", TrackIgnored)

	n, err := Sync(db, []Project{a, b, h})
	if err != nil || n != 3 {
		t.Fatalf("first sync: n=%d err=%v", n, err)
	}
	if got, _ := Get(db, "scratch"); got.Track != TrackIgnored {
		t.Errorf("excluded row track=%d, want ignored", got.Track)
	}
	if err := SetTrack(db, a.ID, TrackTracked); err != nil {
		t.Fatal(err)
	}
	if err := SetBrainNote(db, a.ID, "02_Projects/A/A.md"); err != nil {
		t.Fatal(err)
	}
	if err := SetTrack(db, h.ID, TrackTracked); err != nil {
		t.Fatal(err)
	}

	// Rescan: a gained git, b vanished, c is new, scratch still excluded by name.
	a2 := a
	a2.Git, a2.Remote = true, true
	c := proj("/r/c", "c", "work", TrackNew)
	n, err = Sync(db, []Project{a2, c, h})
	if err != nil || n != 1 {
		t.Fatalf("second sync: n=%d err=%v", n, err)
	}
	got, err := Get(db, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Track != TrackTracked || got.BrainNote != "02_Projects/A/A.md" || !got.Git || !got.Remote {
		t.Errorf("a after rescan: %+v", got)
	}
	if got, _ := Get(db, "scratch"); got.Track != TrackTracked {
		t.Errorf("scratch track reset to %d; existing rows must keep Track", got.Track)
	}
	if _, err := Get(db, "b"); err != nil {
		t.Errorf("vanished row removed: %v", err)
	}
	all, err := List(db, Filter{})
	if err != nil || len(all) != 4 {
		t.Fatalf("list: %d %v", len(all), err)
	}
}

func TestListFilter(t *testing.T) {
	db := openDB(t)
	ps := []Project{
		proj("/w/a", "a", "work", TrackNew),
		proj("/w/b", "b", "work", TrackIgnored),
		proj("/p/c", "c", "private", TrackNew),
	}
	if _, err := Sync(db, ps); err != nil {
		t.Fatal(err)
	}
	if err := SetTrack(db, ps[0].ID, TrackTracked); err != nil {
		t.Fatal(err)
	}
	tracked, newT, ignored := TrackTracked, TrackNew, TrackIgnored
	cases := []struct {
		name string
		f    Filter
		want []string
	}{
		{"all", Filter{}, []string{"c", "a", "b"}}, // by profile, then name
		{"tracked", Filter{Track: &tracked}, []string{"a"}},
		{"new", Filter{Track: &newT}, []string{"c"}},
		{"ignored", Filter{Track: &ignored}, []string{"b"}},
		{"profile", Filter{Profile: "private"}, []string{"c"}},
		{"both", Filter{Track: &newT, Profile: "work"}, nil},
	}
	for _, c := range cases {
		got, err := List(db, c.f)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, p := range got {
			names = append(names, p.Name)
		}
		if !slices.Equal(names, c.want) {
			t.Errorf("%s: got %v want %v", c.name, names, c.want)
		}
	}
}

func TestGetAndSetErrors(t *testing.T) {
	db := openDB(t)
	ps := []Project{
		proj("/w/dup", "dup", "work", TrackNew),
		proj("/p/dup", "dup", "private", TrackNew),
		proj("/p/one", "one", "private", TrackNew),
	}
	if _, err := Sync(db, ps); err != nil {
		t.Fatal(err)
	}
	if _, err := Get(db, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get missing: %v", err)
	}
	if _, err := Get(db, "dup"); !errors.Is(err, ErrAmbiguous) {
		t.Errorf("Get ambiguous: %v", err)
	}
	if p, err := Get(db, ps[0].ID); err != nil || p.Path != "/w/dup" {
		t.Errorf("Get by id: %+v %v", p, err)
	}
	if p, err := Get(db, "/p/one"); err != nil || p.Name != "one" {
		t.Errorf("Get by path: %+v %v", p, err)
	}
	if err := SetTrack(db, "nope", TrackTracked); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetTrack missing: %v", err)
	}
	if err := SetTrack(db, ps[2].ID, 7); err == nil {
		t.Error("SetTrack 7 accepted")
	}
	if err := SetBrainNote(db, "nope", "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetBrainNote missing: %v", err)
	}
}

func TestForPathLongestPrefix(t *testing.T) {
	list := []Project{
		proj("/a", "a", "p", 0),
		proj("/a/foo", "a/foo", "p", 0),
		proj("/a/foo/bar", "a/foo/bar", "p", 0),
		proj("/b/x", "x", "p", 0),
	}
	cases := []struct {
		path string
		want string
		ok   bool
	}{
		{"/a/foo", "/a/foo", true},
		{"/a/foo/", "/a/foo", true},
		{"/a/foo/src/main.go", "/a/foo", true},
		{"/a/foo/bar/baz", "/a/foo/bar", true},
		{"/a/foobar", "/a", true},
		{"/a/foobar/x", "/a", true},
		{"/b/xy", "", false},
		{"/b", "", false},
		{"/c", "", false},
		{"", "", false},
		{"/a/foo/../foo/bar", "/a/foo/bar", true},
	}
	for _, c := range cases {
		got, ok := ForPathIn(list, c.path)
		if ok != c.ok || got.Path != c.want {
			t.Errorf("ForPathIn(%q) = %q,%v want %q,%v", c.path, got.Path, ok, c.want, c.ok)
		}
	}

	db := openDB(t)
	if _, err := Sync(db, list); err != nil {
		t.Fatal(err)
	}
	if p, ok := ForPath(db, "/a/foo/bar/qux"); !ok || p.Name != "a/foo/bar" {
		t.Errorf("ForPath db: %+v %v", p, ok)
	}
	if _, ok := ForPath(db, "/zzz"); ok {
		t.Error("ForPath matched /zzz")
	}
}

func TestForPathInResolvesSymlinks(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	list := []Project{{ID: "a", Path: link}}
	if p, ok := ForPathIn(list, filepath.Join(real, "sub")); !ok || p.ID != "a" {
		t.Fatalf("resolved lookup failed: %v %+v", ok, p)
	}
}

// Projects whose folder is no longer under any configured root are listed (new and tracked ones, not
// ignored ones), and a scan neither untracks nor removes them.
func TestOutsideRootsKeepsTheProjectsAndListsThem(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	base := t.TempDir()
	in, out, gone := filepath.Join(base, "code", "kept"), filepath.Join(base, "vibe", "shop"), filepath.Join(base, "vibe", "old")
	mkdir(t, in)
	mkdir(t, filepath.Join(in, ".git"))
	all := []Project{
		{Name: "kept", Path: in, Profile: "private", Track: TrackTracked},
		{Name: "shop", Path: out, Profile: "yonder", Track: TrackTracked},
		{Name: "fresh", Path: filepath.Join(base, "vibe", "fresh"), Profile: "yonder", Track: TrackNew},
		{Name: "old", Path: gone, Profile: "yonder", Track: TrackIgnored},
	}
	if _, err := Sync(db, all); err != nil {
		t.Fatal(err)
	}
	roots := []config.Root{{Path: filepath.Join(base, "code"), Profile: "private"}}
	got, err := OutsideRoots(db, roots)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range got {
		names = append(names, p.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"fresh", "shop"}) {
		t.Fatalf("outside = %v", names)
	}
	// A scan with the narrowed roots keeps them exactly as they were.
	found, err := Discover(config.Config{Roots: roots})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Sync(db, found); err != nil {
		t.Fatal(err)
	}
	p, err := Get(db, "shop")
	if err != nil || p.Track != TrackTracked || p.Profile != "yonder" {
		t.Fatalf("shop after scan: %+v, %v", p, err)
	}
	// Nothing configured outside: no roots at all lists every live project.
	if got, err := OutsideRoots(db, nil); err != nil || len(got) != 3 {
		t.Fatalf("no roots: %d, %v", len(got), err)
	}
	// A root that covers them all lists none.
	if got, err := OutsideRoots(db, []config.Root{{Path: base, Profile: "private"}}); err != nil || len(got) != 0 {
		t.Fatalf("covering root: %d, %v", len(got), err)
	}
}

func TestSuggestRoots(t *testing.T) {
	ps := []Project{
		{Path: "/home/m/vibe/a", Profile: "yonder"}, {Path: "/home/m/vibe/b", Profile: "yonder"},
		{Path: "/home/m/own/c", Profile: "private"},
	}
	got := SuggestRoots(ps)
	want := []config.Root{{Path: "/home/m/own", Profile: "private"}, {Path: "/home/m/vibe", Profile: "yonder"}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

// A scan never turns a work project into a non-work one: a root that now carries another profile
// (a mistaken or reshuffled [[roots]] entry) leaves the stored work profile alone and says so. The other
// direction, and Sync without a guard, are as before.
func TestSyncGuardedKeepsAWorkProfile(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	cfg := config.Config{WorkProfileName: "acme"}
	dir := t.TempDir()
	shop := Project{Name: "shop", Path: filepath.Join(dir, "shop"), Profile: "acme", Track: TrackTracked}
	own := Project{Name: "own", Path: filepath.Join(dir, "own"), Profile: "private", Track: TrackTracked}
	if _, err := Sync(db, []Project{shop, own}); err != nil {
		t.Fatal(err)
	}
	moved := []Project{{Name: "shop", Path: shop.Path, Profile: "private"}, {Name: "own", Path: own.Path, Profile: "acme"}}
	conflicts, err := ProfileConflicts(db, moved, cfg.IsWork)
	if err != nil || len(conflicts) != 1 || conflicts[0].Name != "shop" || conflicts[0].Stored != "acme" {
		t.Fatalf("conflicts = %+v, %v", conflicts, err)
	}
	_, kept, err := SyncGuarded(db, moved, cfg.IsWork)
	if err != nil || len(kept) != 1 || kept[0].Name != "shop" {
		t.Fatalf("kept = %+v, %v", kept, err)
	}
	if p, _ := Get(db, "shop"); p.Profile != "acme" {
		t.Errorf("the work project's profile changed to %q", p.Profile)
	}
	if p, _ := Get(db, "own"); p.Profile != "acme" { // private -> work is allowed
		t.Errorf("own = %q", p.Profile)
	}
	// With no work profile named, every profile but "private" is work: still never downgraded.
	if _, kept, _ := SyncGuarded(db, []Project{{Name: "shop", Path: shop.Path, Profile: "private"}}, (config.Config{}).IsWork); len(kept) != 1 {
		t.Errorf("unnamed policy: kept = %+v", kept)
	}
	// The explicit way.
	if err := SetProfile(db, ID(shop.Path), "private"); err != nil {
		t.Fatal(err)
	}
	if p, _ := Get(db, "shop"); p.Profile != "private" {
		t.Errorf("SetProfile left %q", p.Profile)
	}
}
