package runner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneOldFiles(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	old, fresh := now.AddDate(0, 0, -45), now.AddDate(0, 0, -3)
	home := t.TempDir()
	age := func(p string, ts time.Time) {
		t.Helper()
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	logDir := func(id string, ts time.Time) string {
		d := filepath.Join(home, "logs", id)
		mustMkdir(t, filepath.Join(d, "claude"))
		mustWrite(t, filepath.Join(d, "claude", "s.jsonl"), "{}")
		mustWrite(t, filepath.Join(d, "summary.md"), "done")
		age(d, ts)
		return d
	}
	bundle := func(name string, ts time.Time) string {
		mustMkdir(t, filepath.Join(home, "out"))
		p := filepath.Join(home, "out", name)
		mustWrite(t, p, "bundle")
		age(p, ts)
		return p
	}
	oldLog := logDir("r-1-aaaaaa", old)
	freshLog := logDir("r-2-bbbbbb", fresh)
	runningLog := logDir("r-3-cccccc", old) // old directory, but the run is still going
	cleaningLog := logDir("r-4-dddddd", old)
	oldBundle := bundle("r-1-aaaaaa.bundle", old)
	oldTmp := bundle("r-5-eeeeee.bundle.tmp", old)
	freshBundle := bundle("r-2-bbbbbb.bundle", fresh)
	runningBundle := bundle("r-3-cccccc.bundle", old)
	stray := bundle("notes.txt", old)
	strayDir := filepath.Join(home, "logs", "not-a-run")
	mustMkdir(t, strayDir)
	age(strayDir, old)
	// A link named like a run is not followed and not removed.
	outside := filepath.Join(t.TempDir(), "outside")
	mustMkdir(t, outside)
	mustWrite(t, filepath.Join(outside, "keep"), "x")
	link := filepath.Join(home, "logs", "r-6-ffffff")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	s := &Server{Home: home, Retain: 30 * 24 * time.Hour,
		runs: map[string]context.CancelFunc{"r-3-cccccc": func() {}}, cleaning: map[string]bool{"r-4-dddddd": true}}
	if n := s.pruneOldFiles(context.Background(), now); n != 3 {
		t.Fatalf("removed %d, want 3 (old log dir, old bundle, old temp bundle)", n)
	}
	for _, p := range []string{oldLog, oldBundle, oldTmp} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s must be removed (err %v)", p, err)
		}
	}
	for _, p := range []string{freshLog, runningLog, cleaningLog, freshBundle, runningBundle, stray, strayDir, link, filepath.Join(outside, "keep")} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s must stay: %v", p, err)
		}
	}
	// Idempotent.
	if n := s.pruneOldFiles(context.Background(), now); n != 0 {
		t.Fatalf("second run removed %d", n)
	}
}

func TestPruneOldFilesOffAndMissingDirs(t *testing.T) {
	home := t.TempDir()
	mustMkdir(t, filepath.Join(home, "logs", "r-1-aaaaaa"))
	old := time.Now().AddDate(-1, 0, 0)
	if err := os.Chtimes(filepath.Join(home, "logs", "r-1-aaaaaa"), old, old); err != nil {
		t.Fatal(err)
	}
	if n := (&Server{Home: home}).pruneOldFiles(context.Background(), time.Now()); n != 0 {
		t.Fatalf("Retain 0 must keep everything, removed %d", n)
	}
	if n := (&Server{Home: filepath.Join(home, "nowhere"), Retain: time.Hour}).pruneOldFiles(context.Background(), time.Now()); n != 0 {
		t.Fatalf("missing dirs: removed %d", n)
	}
}

// The sweep that runs after every run also prunes.
func TestSweepPrunesOldFiles(t *testing.T) {
	home := t.TempDir()
	d := filepath.Join(home, "logs", "r-1-aaaaaa")
	mustMkdir(t, d)
	old := time.Now().AddDate(0, 0, -60)
	if err := os.Chtimes(d, old, old); err != nil {
		t.Fatal(err)
	}
	s := &Server{Home: home, Retain: 30 * 24 * time.Hour}
	s.cleanRunDirsAsync(context.Background())
	s.wg.Wait()
	if _, err := os.Lstat(d); !os.IsNotExist(err) {
		t.Fatalf("old log dir stays: %v", err)
	}
}

// A stopped runner (cancelled context) does not go on deleting.
func TestPruneOldFilesStopsWhenCancelled(t *testing.T) {
	home := t.TempDir()
	d := filepath.Join(home, "logs", "r-1-aaaaaa")
	mustMkdir(t, d)
	old := time.Now().AddDate(0, 0, -60)
	if err := os.Chtimes(d, old, old); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if n := (&Server{Home: home, Retain: time.Hour}).pruneOldFiles(ctx, time.Now()); n != 0 {
		t.Fatalf("removed %d after cancel", n)
	}
	if _, err := os.Lstat(d); err != nil {
		t.Fatal(err)
	}
}
