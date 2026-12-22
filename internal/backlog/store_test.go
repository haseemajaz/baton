package backlog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func noTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

func TestStorePath(t *testing.T) {
	root := t.TempDir()
	s := OpenStore(root)
	if s.Path() != filepath.Join(root, "BACKLOG.md") {
		t.Fatalf("Path = %s", s.Path())
	}
}

func TestLoadMissingFile(t *testing.T) {
	s := OpenStore(t.TempDir())
	d, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if string(d.Bytes()) != string(New().Bytes()) {
		t.Fatalf("Load of missing file = %q", d.Bytes())
	}
	if _, err := os.Stat(s.Path()); !os.IsNotExist(err) {
		t.Fatal("Load created the file")
	}
}

func TestUpdateCreatesFile(t *testing.T) {
	root := t.TempDir()
	s := OpenStore(root)
	var id string
	err := s.Update(func(d *Document) error {
		id = d.Add(Item{Kind: 'T', Title: "first", Status: Ready}).ID
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if id != "T-1" {
		t.Fatalf("id = %s", id)
	}
	got := readFile(t, s.Path())
	want := strings.Replace(string(New().Bytes()), "## Ready\n", "## Ready\n- [ ] T-1 first\n", 1)
	if got != want {
		t.Fatalf("file = %q, want %q", got, want)
	}
	noTempFiles(t, root)
}

func TestUpdateFnErrorWritesNothing(t *testing.T) {
	root := t.TempDir()
	s := OpenStore(root)
	writeFile(t, s.Path(), "## Ready\n- [ ] T-1 a\n")
	boom := errors.New("boom")
	err := s.Update(func(d *Document) error {
		d.Add(Item{Kind: 'T', Title: "b", Status: Ready})
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if got := readFile(t, s.Path()); got != "## Ready\n- [ ] T-1 a\n" {
		t.Fatalf("file changed: %q", got)
	}
	noTempFiles(t, root)
}

func TestUpdatePreservesUnknownContent(t *testing.T) {
	root := t.TempDir()
	s := OpenStore(root)
	src := "# Backlog\r\n\r\nfree text\r\n\r\n## Ready\r\n- [ ] T-1 a\r\n\r\n## Notes\r\nx"
	writeFile(t, s.Path(), src)
	if err := s.Update(func(d *Document) error { return d.Move("T-1", InProgress) }); err != nil {
		t.Fatal(err)
	}
	want := "# Backlog\r\n\r\nfree text\r\n\r\n## Ready\r\n\r\n## In progress\r\n- [ ] T-1 a\r\n\r\n## Notes\r\nx"
	if got := readFile(t, s.Path()); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestUpdateConflict(t *testing.T) {
	cases := []struct {
		name     string
		initial  string // "" = file missing
		external string
	}{
		{"modified", "## Ready\n- [ ] T-1 a\n", "## Ready\n- [ ] T-1 a edited by the owner\n"},
		{"created meanwhile", "", "# Backlog\n\n## Ready\n- [ ] T-7 mine\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			s := OpenStore(root)
			if c.initial != "" {
				writeFile(t, s.Path(), c.initial)
			}
			err := s.Update(func(d *Document) error {
				d.Add(Item{Kind: 'T', Title: "from baton", Status: Ready})
				writeFile(t, s.Path(), c.external) // editor saves mid-update
				return nil
			})
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("err = %v, want ErrConflict", err)
			}
			if got := readFile(t, s.Path()); got != c.external {
				t.Fatalf("external content overwritten: %q", got)
			}
			noTempFiles(t, root)
		})
	}
}

func TestUpdateConflictOnDelete(t *testing.T) {
	root := t.TempDir()
	s := OpenStore(root)
	writeFile(t, s.Path(), "## Ready\n")
	err := s.Update(func(d *Document) error {
		d.Add(Item{Kind: 'T', Title: "x", Status: Ready})
		return os.Remove(s.Path())
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(s.Path()); !os.IsNotExist(err) {
		t.Fatal("deleted file was recreated")
	}
}

func TestArchiveCountsForIDs(t *testing.T) {
	root := t.TempDir()
	s := OpenStore(root)
	writeFile(t, filepath.Join(root, "docs", "backlog-archive.md"),
		"# Backlog archive\n\n- [x] T-90 ancient\n  Evidence: mentions T-500 in body\n- [x] D-3 old decision\n")
	writeFile(t, s.Path(), "## Ready\n- [ ] T-2 a\n")
	d, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if d.ReservedMax['T'] != 90 || d.ReservedMax['D'] != 3 {
		t.Fatalf("ReservedMax = %v", d.ReservedMax)
	}
	var tid, did string
	err = s.Update(func(d *Document) error {
		tid = d.Add(Item{Kind: 'T', Title: "next", Status: Ready}).ID
		did = d.Add(Item{Kind: 'D', Title: "q", Status: NeedsDecision}).ID
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if tid != "T-91" || did != "D-4" {
		t.Fatalf("ids = %s %s", tid, did)
	}
}

func TestUpdateArchivesDoneBeyond30(t *testing.T) {
	root := t.TempDir()
	s := OpenStore(root)
	var b strings.Builder
	b.WriteString("# Backlog\n\n## Done\n")
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&b, "- [x] T-%d d%d\n", i, i)
	}
	writeFile(t, s.Path(), b.String())
	err := s.Update(func(d *Document) error {
		d.Add(Item{Kind: 'T', Title: "d31", Status: Done})
		d.Add(Item{Kind: 'T', Title: "d32", Status: Done})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	archive := readFile(t, filepath.Join(root, "docs", "backlog-archive.md"))
	if archive != "# Backlog archive\n\n- [x] T-1 d1\n- [x] T-2 d2\n" {
		t.Fatalf("archive = %q", archive)
	}
	got := readFile(t, s.Path())
	if strings.Contains(got, "T-1 d1\n") || strings.Contains(got, "T-2 d2\n") || !strings.Contains(got, "- [x] T-32 d32\n") {
		t.Fatalf("backlog = %s", got)
	}
	// Second round appends, keeps the header once.
	if err := s.Update(func(d *Document) error { d.Add(Item{Kind: 'T', Title: "d33", Status: Done}); return nil }); err != nil {
		t.Fatal(err)
	}
	archive = readFile(t, filepath.Join(root, "docs", "backlog-archive.md"))
	if archive != "# Backlog archive\n\n- [x] T-1 d1\n- [x] T-2 d2\n- [x] T-3 d3\n" {
		t.Fatalf("archive = %q", archive)
	}
	// Archived IDs are never reused even when the file no longer has them.
	writeFile(t, s.Path(), "## Ready\n")
	var id string
	if err := s.Update(func(d *Document) error { id = d.Add(Item{Kind: 'T', Title: "n", Status: Ready}).ID; return nil }); err != nil {
		t.Fatal(err)
	}
	if id != "T-4" {
		t.Fatalf("id = %s, want T-4", id)
	}
	noTempFiles(t, root)
	noTempFiles(t, filepath.Join(root, "docs"))
}

func TestUpdateNoChangeLeavesFileUntouched(t *testing.T) {
	root := t.TempDir()
	s := OpenStore(root)
	src := "## Ready\n- [ ] T-1 a"
	writeFile(t, s.Path(), src)
	before, err := os.Stat(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Update(func(*Document) error { return nil }); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || readFile(t, s.Path()) != src {
		t.Fatal("no-op update rewrote the file")
	}
}

func TestConcurrentUpdatesSerialize(t *testing.T) {
	root := t.TempDir()
	const n = 20
	var wg sync.WaitGroup
	ids := make([]string, n)
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			s := OpenStore(root) // separate Store values, same file
			errs[i] = s.Update(func(d *Document) error {
				ids[i] = d.Add(Item{Kind: 'T', Title: fmt.Sprintf("job %d", i), Status: Ready}).ID
				return nil
			})
		})
	}
	wg.Wait()
	seen := map[string]bool{}
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("update %d: %v", i, errs[i])
		}
		if seen[ids[i]] {
			t.Fatalf("duplicate id %s", ids[i])
		}
		seen[ids[i]] = true
	}
	d, err := OpenStore(root).Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := len(d.Items()); got != n {
		t.Fatalf("file has %d items, want %d", got, n)
	}
	if len(d.Problems()) != 0 {
		t.Fatalf("problems: %+v", d.Problems())
	}
}

func TestLockLivesInDataDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir()) // a sandbox with its own TMPDIR must share the lock
	s := OpenStore(t.TempDir())
	dir := filepath.Join(home, ".local", "share", "baton", "locks")
	if got := filepath.Dir(s.lockPath()); got != dir {
		t.Fatalf("lock dir = %s, want %s", got, dir)
	}
	if err := s.Update(func(d *Document) error { d.Add(Item{Title: "x"}); return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.lockPath()); err != nil {
		t.Fatalf("lock file not created: %v", err)
	}
	if OpenStore(s.root).lockPath() != s.lockPath() {
		t.Fatal("lock path not stable")
	}
}

func TestHoldBlocksOtherWritersAndAllowsOwnUpdate(t *testing.T) {
	root := t.TempDir()
	held, release, err := OpenStore(root).Hold()
	if err != nil {
		t.Fatal(err)
	}
	other := make(chan error, 1)
	go func() {
		other <- OpenStore(root).Update(func(d *Document) error {
			d.Add(Item{Kind: 'T', Title: "other writer", Status: Ready})
			return nil
		})
	}()
	// The holder can write without deadlocking on its own lock.
	if err := held.Update(func(d *Document) error {
		d.Add(Item{Kind: 'T', Title: "holder", Status: Ready})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-other:
		t.Fatalf("other writer ran while the lock was held: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	release()
	if err := <-other; err != nil {
		t.Fatal(err)
	}
	d, err := OpenStore(root).Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := len(d.Items()); got != 2 {
		t.Fatalf("items = %d, want 2", got)
	}
}
