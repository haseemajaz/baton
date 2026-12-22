package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A run dir with read-only directories (Go's module cache makes them 0555)
// is removed completely; a link in it is not followed.
func TestRemoveTreeRemovesReadOnlyDirs(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(filepath.Join(outside, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outside, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o755) })
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, dir string)
	}{
		{"module cache", func(t *testing.T, dir string) {
			mod := filepath.Join(dir, "go", "pkg", "mod", "example.com", "m@v1.0.0")
			mustMkdir(t, mod)
			mustWrite(t, filepath.Join(mod, "go.mod"), "module example.com/m\n")
			for _, d := range []string{mod, filepath.Dir(mod)} {
				if err := os.Chmod(d, 0o555); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{"unreadable dir", func(t *testing.T, dir string) {
			d := filepath.Join(dir, "home", "locked")
			mustMkdir(t, filepath.Join(d, "inner"))
			if err := os.Chmod(d, 0o000); err != nil {
				t.Fatal(err)
			}
		}},
		{"link to a read-only dir", func(t *testing.T, dir string) {
			mustMkdir(t, dir)
			if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "r-1-aaaaaa")
			tc.build(t, dir)
			if err := removeTree(dir); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Fatalf("run dir still there: %v", err)
			}
		})
	}
	if fi, err := os.Stat(outside); err != nil || fi.Mode().Perm() != 0o555 {
		t.Fatalf("a link was followed: %v %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Fatalf("a link target lost its content: %v", err)
	}
}

// An agent that fills Go's module cache (0555 dirs) still leaves no run dir.
func TestRunDirWithReadOnlyModuleCacheGoes(t *testing.T) {
	script := `#!/bin/sh
mkdir -p "$GOPATH/pkg/mod/example.com/m@v1.0.0" && echo x > "$GOPATH/pkg/mod/example.com/m@v1.0.0/go.mod"
chmod 0555 "$GOPATH/pkg/mod/example.com/m@v1.0.0" "$GOPATH/pkg/mod/example.com"
echo '{"result":"ok","is_error":false,"total_cost_usd":0}'
`
	for name, mod := range map[string]func(*Server){"helper": nil, "in process": func(s *Server) { s.Helper = nil }} {
		t.Run(name, func(t *testing.T) {
			h := newHarnessWith(t, os.Getuid(), script, mod)
			const id = "r-1-0555aa"
			if _, err := h.cl.Run(context.Background(), h.request(id)); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(h.home, "work", id)); !os.IsNotExist(err) {
				t.Fatalf("run dir left behind: %v", err)
			}
		})
	}
}

// leaveRunDir makes work/<id> as a run that could not clean up leaves it:
// a clone, a login copy and Go's read-only module cache.
func leaveRunDir(t *testing.T, home, id string) string {
	t.Helper()
	dir := filepath.Join(home, "work", id)
	mod := filepath.Join(dir, "go", "pkg", "mod", "example.com", "m@v1.0.0")
	mustMkdir(t, mod)
	mustMkdir(t, filepath.Join(dir, "home", ".codex"))
	mustWrite(t, filepath.Join(dir, "home", ".codex", "auth.json"), loginA)
	mustWrite(t, filepath.Join(mod, "go.mod"), "module example.com/m\n")
	for _, d := range []string{mod, filepath.Dir(mod)} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// waitGone waits up to 20 s for p to disappear.
func waitGone(t *testing.T, p string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, err := os.Lstat(p); os.IsNotExist(err) {
			return
		}
	}
	t.Fatalf("%s still there", p)
}

// Run dirs an earlier runner left go at start, through the helper; what is
// not a run dir stays.
func TestStartRemovesLeftoverRunDirs(t *testing.T) {
	var left, other string
	newHarnessWith(t, os.Getuid(), "#!/bin/sh\ntrue\n", func(s *Server) {
		left = leaveRunDir(t, s.Home, "r-1-1ef7aa")
		other = filepath.Join(s.Home, "work", "notes")
		mustWrite(t, other, "x")
	})
	waitGone(t, left)
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("a file that is no run dir was removed: %v", err)
	}
}

// After every run the runner also removes run dirs left by other runs. The
// agent makes this one while it runs, so only the sweep after the run can
// remove it.
func TestRunRemovesLeftoverRunDirs(t *testing.T) {
	h := newHarness(t, os.Getuid(), `#!/bin/sh
left="$HOME/../../r-2-1ef7bb"
mkdir -p "$left/go/pkg/mod/m" && echo x > "$left/go/pkg/mod/m/go.mod" && chmod 0555 "$left/go/pkg/mod/m"
echo '{"result":"ok","is_error":false,"total_cost_usd":0}'
`)
	left := filepath.Join(h.home, "work", "r-2-1ef7bb")
	if _, err := h.cl.Run(context.Background(), h.request("r-3-0c0c0c")); err != nil {
		t.Fatal(err)
	}
	waitGone(t, left)
}

// The sweep never touches the dir of a run that is running, and a run id
// whose leftover dir is being removed cannot start.
func TestCleanRunDirsSkipsRunningRuns(t *testing.T) {
	home := t.TempDir()
	running := leaveRunDir(t, home, "r-4-aaaaaa")
	left := leaveRunDir(t, home, "r-5-bbbbbb")
	s := &Server{Home: home, runs: map[string]context.CancelFunc{"r-4-aaaaaa": func() {}}}
	s.cleanRunDirs(context.Background())
	if _, err := os.Stat(running); err != nil {
		t.Fatalf("a running run's dir was removed: %v", err)
	}
	if _, err := os.Lstat(left); !os.IsNotExist(err) {
		t.Fatalf("leftover run dir still there: %v", err)
	}
	t.Cleanup(func() { _ = removeTree(running) })
	if _, ok, err := s.claim("r-6-cccccc"); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if _, err := s.register("r-6-cccccc", func() {}); err == nil {
		t.Fatal("a run started with the id of a run dir being removed")
	}
	if _, ok, _ := s.claim("r-4-aaaaaa"); ok {
		t.Fatal("claimed a running run's dir")
	}
}

// One run's export into logs/ is capped at 64 MiB: a session log that no
// longer fits is left out, the summary and the rest still come, and an
// export that announces more is refused.
func TestExportIsCapped(t *testing.T) {
	if maxExport > 64<<20 {
		t.Fatalf("maxExport %d over 64 MiB", maxExport)
	}
	dir := filepath.Join(t.TempDir(), "r-1-aaaaaa")
	proj := filepath.Join(dir, "home", ".claude", "projects", "p")
	mustMkdir(t, proj)
	mustWrite(t, filepath.Join(dir, "summary.md"), "done")
	for _, name := range []string{"a.jsonl", "b.jsonl"} { // sparse: no disk used
		f, err := os.Create(filepath.Join(proj, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(maxExport * 5 / 8); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	mustWrite(t, filepath.Join(proj, "c.jsonl"), "{}\n")
	logs := t.TempDir()
	pr, pw := io.Pipe()
	go func() { _ = pw.CloseWithError(exportRun(dir, pw)) }()
	x, err := importExport(pr, logs)
	if err != nil || string(x.summary) != "done" {
		t.Fatalf("import: %q %v", x.summary, err)
	}
	total := int64(0)
	for _, name := range []string{"a.jsonl", "b.jsonl", "c.jsonl"} {
		if fi, err := os.Stat(filepath.Join(logs, "claude", "p", name)); err == nil {
			total += fi.Size()
		}
	}
	if _, err := os.Stat(filepath.Join(logs, "claude", "p", "b.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("the log over the cap was exported: %v", err)
	}
	if _, err := os.Stat(filepath.Join(logs, "claude", "p", "c.jsonl")); err != nil || total > maxExport {
		t.Fatalf("exported %d bytes, c.jsonl: %v", total, err)
	}
	// The runner refuses an export whose sizes add up to more.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "claude/p/big.jsonl", Typeflag: tar.TypeReg, Size: maxExport + 1, Mode: 0o640}); err != nil {
		t.Fatal(err)
	}
	_ = tw.Flush()
	if _, err := importExport(&buf, t.TempDir()); err == nil {
		t.Fatal("an export over the cap was accepted")
	}
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, p, body string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A leftover dir that cannot be removed is tried again only after a
// backoff, doubling from a minute up to an hour.
func TestCleanRunDirsBacksOff(t *testing.T) {
	home := t.TempDir()
	left := leaveRunDir(t, home, "r-7-aaaaaa")
	t.Cleanup(func() { _ = removeTree(left) })
	calls := filepath.Join(t.TempDir(), "calls")
	helper := filepath.Join(t.TempDir(), "helper")
	mustWrite(t, helper, "#!/bin/sh\necho \"$*\" >> '"+calls+"'\nexit 1\n")
	if err := os.Chmod(helper, 0o755); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	s := &Server{Home: home, Helper: []string{helper}, Path: "/usr/bin:/bin", Log: slog.New(slog.NewTextHandler(&logs, nil))}
	count := func() int {
		b, _ := os.ReadFile(calls)
		return strings.Count(string(b), "\n")
	}
	s.cleanRunDirs(context.Background())
	s.cleanRunDirs(context.Background())
	if n := count(); n != 1 {
		t.Fatalf("helper ran %d times, want 1 (second sweep within the backoff)", n)
	}
	if !strings.Contains(logs.String(), "run dir left behind") {
		t.Fatalf("not logged: %s", logs.String())
	}
	if r := s.cleanRetry["r-7-aaaaaa"]; r.fails != 1 || time.Until(r.next) < 50*time.Second || time.Until(r.next) > cleanBackoffBase {
		t.Fatalf("retry %+v", r)
	}
	for want := 2; want <= 9; want++ {
		s.mu.Lock()
		r := s.cleanRetry["r-7-aaaaaa"]
		r.next = time.Time{}
		s.cleanRetry["r-7-aaaaaa"] = r
		s.mu.Unlock()
		s.cleanRunDirs(context.Background())
		if n := count(); n != want {
			t.Fatalf("helper ran %d times, want %d", n, want)
		}
	}
	if r := s.cleanRetry["r-7-aaaaaa"]; r.fails != 9 || time.Until(r.next) > cleanBackoffMax || time.Until(r.next) < cleanBackoffMax-time.Minute {
		t.Fatalf("backoff not capped: %+v", r)
	}
	// Once the dir is gone its backoff is forgotten.
	if err := removeTree(left); err != nil {
		t.Fatal(err)
	}
	s.cleanRunDirs(context.Background())
	if _, ok := s.cleanRetry["r-7-aaaaaa"]; ok {
		t.Fatal("backoff kept for a dir that is gone")
	}
}

// The sweep runs in the background, one at a time; a request meanwhile
// makes it run once more.
func TestCleanRunDirsAsyncRunsOneAtATime(t *testing.T) {
	home := t.TempDir()
	s := &Server{Home: home}
	s.mu.Lock()
	s.sweeping = true // a sweep is running
	s.mu.Unlock()
	s.cleanRunDirsAsync(context.Background())
	s.mu.Lock()
	again := s.sweepAgain
	s.sweeping, s.sweepAgain = false, false
	s.mu.Unlock()
	if !again {
		t.Fatal("a request during a sweep was dropped")
	}
	left := leaveRunDir(t, home, "r-8-aaaaaa")
	s.cleanRunDirsAsync(context.Background())
	waitGone(t, left)
	s.wg.Wait()
	if s.sweeping {
		t.Fatal("sweep still marked running")
	}
}
