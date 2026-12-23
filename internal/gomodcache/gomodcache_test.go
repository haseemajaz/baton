package gomodcache

import (
	"archive/zip"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/gitenv"
)

func run(t *testing.T, dir string, env []string, name string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = dir, append(gitenv.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func write(t *testing.T, p, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// upstreamWith is a file module proxy that serves example.com/dep v1.0.0.
func upstreamWith(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	v := filepath.Join(dir, "example.com", "dep", "@v")
	write(t, filepath.Join(v, "list"), "v1.0.0\n")
	write(t, filepath.Join(v, "v1.0.0.info"), `{"Version":"v1.0.0"}`)
	write(t, filepath.Join(v, "v1.0.0.mod"), "module example.com/dep\n")
	f, err := os.Create(filepath.Join(v, "v1.0.0.zip"))
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	for name, text := range map[string]string{"go.mod": "module example.com/dep\n", "dep.go": "package dep\n\nconst N = 7\n"} {
		w, err := z.Create("example.com/dep@v1.0.0/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return "file://" + dir
}

func repoWith(t *testing.T, files map[string]string) (repo, sha string) {
	t.Helper()
	repo = t.TempDir()
	for p, text := range files {
		write(t, filepath.Join(repo, p), text)
	}
	id := []string{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.invalid"}
	for _, a := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "-m", "x"}, {"rev-parse", "HEAD"}} {
		out, err := run(t, repo, id, "git", a...)
		if err != nil {
			t.Fatalf("git %v: %v %s", a, err, out)
		}
		sha = strings.TrimSpace(out)
	}
	return repo, sha
}

func newCache(t *testing.T, proxy string) *Cache {
	t.Helper()
	base := t.TempDir()
	repos := filepath.Join(base, "repos")
	if err := os.Mkdir(repos, 0o750); err != nil {
		t.Fatal(err)
	}
	// As bootstrap.sh makes it.
	dir := Dir(repos)
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o750|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	return &Cache{Dir: dir, Group: repos, Proxy: proxy, SumDB: "off", free: func(string) (float64, error) { return 90, nil }}
}

// An agent without any network builds against a module that Baton fetched, also for a nested module
// that replaces a sibling folder.
func TestFillThenBuildOffline(t *testing.T) {
	const need = "\nrequire example.com/dep v1.0.0\n"
	repo, sha := repoWith(t, map[string]string{
		"go.mod":          "module example.com/app\n\ngo 1.21\n" + need,
		"main.go":         "package main\n\nimport \"example.com/dep\"\n\nfunc main() { println(dep.N) }\n",
		"lib/go.mod":      "module example.com/lib\n\ngo 1.21\n",
		"tool/go.mod":     "module example.com/tool\n\ngo 1.21\n\nrequire example.com/lib v0.0.0\n\nreplace example.com/lib => ../lib\n",
		"testdata/go.mod": "not a module file",
	})
	c := newCache(t, upstreamWith(t))
	n, err := c.Fill(context.Background(), repo, sha)
	if err != nil || n != 3 {
		t.Fatalf("Fill = %d, %v", n, err)
	}
	if es, err := os.ReadDir(c.Dir); err != nil || len(es) != 1 || es[0].Name() != "cache" {
		t.Fatalf("the cache holds %v (%v), want the downloads only", es, err)
	}

	// The agent's side: its own empty module cache, the shared one as proxy, nothing reachable behind it.
	_, rest, _ := strings.Cut(AgentProxy(c.Dir), "|")
	proxy, _, _ := strings.Cut(rest, ",")
	own := t.TempDir()
	out, err := run(t, repo, []string{"GOENV=off", "GOFLAGS=-modcacherw -mod=mod", "GOPROXY=" + proxy + ",off", "GOSUMDB=off", "GOTOOLCHAIN=local",
		"GOPATH=" + own, "GOMODCACHE=" + filepath.Join(own, "mod")}, "go", "build", "-o", filepath.Join(own, "app"), ".")
	if err != nil {
		t.Fatalf("offline build: %v\n%s", err, out)
	}
}

func TestFillReportsWhatItCannotFetchAndGoesOn(t *testing.T) {
	repo, sha := repoWith(t, map[string]string{
		"a/go.mod": "module example.com/a\n\ngo 1.21\n\nrequire example.com/missing v1.0.0\n",
		"b/go.mod": "module example.com/b\n\ngo 1.21\n\nrequire example.com/dep v1.0.0\n",
	})
	c := newCache(t, upstreamWith(t))
	if _, err := c.Fill(context.Background(), repo, sha); err == nil || !strings.Contains(err.Error(), "example.com/missing") {
		t.Fatalf("err = %v, want the missing module named", err)
	}
	if _, err := os.Stat(filepath.Join(c.Dir, "cache", "download", "example.com", "dep", "@v", "v1.0.0.zip")); err != nil {
		t.Fatal("the other module was not fetched: ", err)
	}
}

// A changed module does not get past go.sum into the cache.
func TestFillVerifiesChecksums(t *testing.T) {
	repo, sha := repoWith(t, map[string]string{
		"go.mod": "module example.com/a\n\ngo 1.21\n\nrequire example.com/dep v1.0.0\n",
		"go.sum": "example.com/dep v1.0.0 h1:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\n",
	})
	if _, err := newCache(t, upstreamWith(t)).Fill(context.Background(), repo, sha); err == nil || !strings.Contains(err.Error(), "SECURITY ERROR") && !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("err = %v, want a checksum error", err)
	}
}

func TestFillWithoutGoModules(t *testing.T) {
	repo, sha := repoWith(t, map[string]string{"README.md": "x"})
	c := newCache(t, "off")
	if n, err := c.Fill(context.Background(), repo, sha); n != 0 || err != nil {
		t.Fatalf("Fill = %d, %v", n, err)
	}
}

// The go command sees nothing of Baton's environment, runs no version control tool and no other toolchain.
func TestDownloadEnvironment(t *testing.T) {
	t.Setenv("BATON_SECRET", "s3cret")
	t.Setenv("GOPRIVATE", "example.com")
	env := strings.Join((&Cache{Dir: "/c"}).env("/t"), "\n")
	for _, bad := range []string{"s3cret", "GOPRIVATE", "direct"} {
		if strings.Contains(env, bad) {
			t.Errorf("environment holds %q:\n%s", bad, env)
		}
	}
	for _, want := range []string{"GOTOOLCHAIN=local", "GOENV=off", "GOPROXY=https://proxy.golang.org\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("environment lacks %q", want)
		}
	}
	if Dir("") != "" || Dir("/srv/baton/repos/") != "/srv/baton/gomod" {
		t.Error("Dir")
	}
}

// Baton's unit may not set the setgid bit, so the directory comes from bootstrap.sh and is only checked.
func TestFillWantsTheDirectoryBootstrapMakes(t *testing.T) {
	repo, sha := repoWith(t, map[string]string{"go.mod": "module example.com/a\n\ngo 1.21\n"})
	for name, change := range map[string]func(dir string) error{
		"missing":         os.Remove,
		"no setgid":       func(d string) error { return os.Chmod(d, 0o750) },
		"open to others":  func(d string) error { return os.Chmod(d, 0o755|os.ModeSetgid) },
		"group may write": func(d string) error { return os.Chmod(d, 0o770|os.ModeSetgid) },
		"a link": func(d string) error {
			if err := os.Remove(d); err != nil {
				return err
			}
			return os.Symlink(t.TempDir(), d)
		},
	} {
		c := newCache(t, "off")
		if err := change(c.Dir); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Fill(context.Background(), repo, sha); err == nil || !strings.Contains(err.Error(), "bootstrap.sh") {
			t.Errorf("%s: err = %v, want bootstrap.sh named", name, err)
		}
	}
}

// git stores any entry name; one named ".." must not lead a write out of the temp folder.
func TestFillRefusesPathsOutsideTheTree(t *testing.T) {
	repo, _ := repoWith(t, map[string]string{"x": "x"})
	git := func(stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env, cmd.Stdin = repo, append(gitenv.Environ(), "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.invalid",
			"GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.invalid"), strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	blob := git("module example.com/evil\n", "hash-object", "-w", "--stdin")
	raw := func(mode, name, oid string) string { // a tree object, without mktree's checks
		b := make([]byte, 20)
		for i := range b {
			n := 0
			for _, ch := range oid[2*i : 2*i+2] {
				n = n*16 + strings.IndexRune("0123456789abcdef", ch)
			}
			b[i] = byte(n)
		}
		return git(mode+" "+name+"\x00"+string(b), "hash-object", "-w", "-t", "tree", "--stdin", "--literally")
	}
	tree := raw("40000", "a", raw("40000", "..", raw("40000", "..", raw("40000", "victim", raw("100644", "go.mod", blob)))))
	sha := git("", "commit-tree", "-m", "evil", tree)
	c := newCache(t, "off")
	if _, err := c.Fill(context.Background(), repo, sha); err == nil || !strings.Contains(err.Error(), "refused path") {
		t.Fatalf("err = %v, want the path refused", err)
	}
}

// The cache knows only the versions Baton fetched: an agent that asks for the newest must hear it from
// the public proxy, and still gets a download the public proxy refuses to it from the cache.
func TestAgentsSeeNewVersions(t *testing.T) {
	up := upstreamWith(t)
	c := newCache(t, up)
	repo, sha := repoWith(t, map[string]string{"go.mod": "module example.com/a\n\ngo 1.21\n\nrequire example.com/dep v1.0.0\n"})
	if _, err := c.Fill(context.Background(), repo, sha); err != nil {
		t.Fatal(err)
	}
	v := filepath.Join(strings.TrimPrefix(up, "file://"), "example.com", "dep", "@v")
	write(t, filepath.Join(v, "list"), "v1.0.0\nv1.5.0\n")
	write(t, filepath.Join(v, "v1.5.0.info"), `{"Version":"v1.5.0"}`)
	write(t, filepath.Join(v, "v1.5.0.mod"), "module example.com/dep\n")
	if err := os.Remove(filepath.Join(v, "v1.0.0.zip")); err != nil { // the refused redirect
		t.Fatal(err)
	}
	proxy := strings.Replace(AgentProxy(c.Dir), upstream, up, 1)
	if !strings.HasPrefix(proxy, up+"|") {
		t.Fatalf("GOPROXY %q does not ask the public proxy first", proxy)
	}
	own := t.TempDir()
	env := []string{"GOENV=off", "GOFLAGS=-modcacherw", "GOPROXY=" + strings.TrimSuffix(proxy, ",direct") + ",off", "GOSUMDB=off", "GOTOOLCHAIN=local", "GOPATH=" + own,
		"GOMODCACHE=" + filepath.Join(own, "mod")}
	if out, err := run(t, repo, env, "go", "list", "-m", "-f", "{{.Version}}", "example.com/dep@latest"); err != nil || !strings.Contains(out, "v1.5.0") {
		t.Fatalf("latest = %v %s, want v1.5.0", err, out)
	}
	if out, err := run(t, repo, env, "go", "mod", "download", "example.com/dep@v1.0.0"); err != nil {
		t.Fatalf("download from the cache: %v %s", err, out)
	}
}

func TestFillRemembers(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	fake := filepath.Join(t.TempDir(), "go")
	script := func(exit string) {
		t.Helper()
		if err := os.WriteFile(fake, []byte("#!/bin/sh\necho x >> "+calls+"\nmkdir -p \"$GOMODCACHE/cache/download\"\nexit "+exit+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	count := func() int {
		b, _ := os.ReadFile(calls)
		return strings.Count(string(b), "x")
	}
	repo, sha := repoWith(t, map[string]string{"go.mod": "module example.com/a\n\ngo 1.21\n"})
	c := newCache(t, "off")
	now := time.Now()
	c.Go, c.now = fake, func() time.Time { return now }
	fill := func() error { _, err := c.Fill(context.Background(), repo, sha); return err }

	script("1")
	if fill() == nil || fill() != nil || count() != 1 {
		t.Fatalf("a failure must be reported once and not retried at once (%d calls)", count())
	}
	now = now.Add(retryAfter + time.Second)
	script("0")
	if err := fill(); err != nil || count() != 2 {
		t.Fatalf("no retry after a while: %v, %d calls", err, count())
	}
	if err := fill(); err != nil || count() != 2 {
		t.Fatalf("fetched the same modules again: %v, %d calls", err, count())
	}
	if err := os.RemoveAll(filepath.Join(c.Dir, "cache")); err != nil { // the owner made room
		t.Fatal(err)
	}
	if err := fill(); err != nil || count() != 3 {
		t.Fatalf("an emptied cache was not filled again: %v, %d calls", err, count())
	}
}

func TestFillStopsWhenTheDiskFillsUp(t *testing.T) {
	repo, sha := repoWith(t, map[string]string{"go.mod": "module example.com/a\n\ngo 1.21\n"})
	fake := filepath.Join(t.TempDir(), "go")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, first := range map[string]float64{"before": 5, "during": 50} {
		c := newCache(t, "off")
		pct := first
		c.Go, c.free = fake, func(string) (float64, error) { p := pct; pct = 5; return p, nil }
		start := time.Now()
		if _, err := c.Fill(context.Background(), repo, sha); err == nil || !strings.Contains(err.Error(), "disk space") || time.Since(start) > 20*time.Second {
			t.Errorf("%s: err = %v after %s", name, err, time.Since(start))
		}
	}
}

func TestFillHonoursCancel(t *testing.T) {
	repo, sha := repoWith(t, map[string]string{"go.mod": "module example.com/a\n\ngo 1.21\n"})
	fake := filepath.Join(t.TempDir(), "go")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := newCache(t, "off")
	c.Go = fake
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	if _, err := c.Fill(ctx, repo, sha); err == nil || time.Since(start) > 15*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(start))
	}
}

// While one project downloads, a project whose modules are there does not wait, a waiting run can be
// cancelled, and a run that only waited is not remembered as failed.
func TestFillDoesNotWaitForAnotherDownload(t *testing.T) {
	repoA, shaA := repoWith(t, map[string]string{"go.mod": "module example.com/a\n\ngo 1.21\n"})
	repoB, shaB := repoWith(t, map[string]string{"go.mod": "module example.com/b\n\ngo 1.21\n"})
	c := newCache(t, "off")
	if _, err := c.Fill(context.Background(), repoA, shaA); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(c.Dir, "cache", "download"), 0o750); err != nil {
		t.Fatal(err)
	}
	c.slot <- struct{}{} // another project's download is running
	done := make(chan error, 1)
	go func() { _, err := c.Fill(context.Background(), repoA, shaA); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a project with nothing to fetch waited for another project's download")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Fill(ctx, repoB, shaB); err == nil {
		t.Fatal("a cancelled wait returned no error")
	}
	<-c.slot
	if n, err := c.Fill(context.Background(), repoB, shaB); n != 1 || err != nil {
		t.Fatalf("after waiting only: n = %d, err = %v; want the modules fetched", n, err)
	}
}

// A folder bootstrap.sh had not made yet is looked at again by the next run.
func TestFillTriesAgainAfterASetupError(t *testing.T) {
	repo, sha := repoWith(t, map[string]string{"go.mod": "module example.com/a\n\ngo 1.21\n"})
	c := newCache(t, "off")
	if err := os.Chmod(c.Dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Fill(context.Background(), repo, sha); err == nil {
		t.Fatal("no error for a folder without setgid")
	}
	if err := os.Chmod(c.Dir, 0o750|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Fill(context.Background(), repo, sha); n != 1 || err != nil {
		t.Fatalf("n = %d, err = %v", n, err)
	}
}
