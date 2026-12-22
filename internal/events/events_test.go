package events

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/state"
)

func openDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestRecordAndList(t *testing.T) {
	db := openDB(t)
	start := time.Now().Add(-time.Second)
	recs := []struct{ kind, pid, text string }{
		{"backlog", "p1", "added T-1"},
		{"session", "p2", "claude session"},
		{"gate", "", "gitleaks ok"},
	}
	for _, r := range recs {
		if err := Record(db, r.kind, r.pid, r.text); err != nil {
			t.Fatal(err)
		}
	}
	// An old event outside the window.
	if _, err := db.Exec(`INSERT INTO events (ts, kind, project_id, text) VALUES (?, 'old', '', 'old')`, start.Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		since time.Time
		limit int
		want  []string
	}{
		{"window newest first", start, 0, []string{"gate", "session", "backlog"}},
		{"limit", start, 2, []string{"gate", "session"}},
		{"all", time.Time{}, 0, []string{"gate", "session", "backlog", "old"}},
		{"future", time.Now().Add(time.Hour), 10, nil},
	}
	for _, c := range cases {
		got, err := List(db, c.since, c.limit)
		if err != nil {
			t.Fatal(err)
		}
		var kinds []string
		for _, e := range got {
			kinds = append(kinds, e.Kind)
		}
		if len(kinds) != len(c.want) {
			t.Errorf("%s: got %v want %v", c.name, kinds, c.want)
			continue
		}
		for i := range kinds {
			if kinds[i] != c.want[i] {
				t.Errorf("%s: got %v want %v", c.name, kinds, c.want)
				break
			}
		}
	}
	got, _ := List(db, start, 1)
	if len(got) != 1 || got[0].ID == 0 || got[0].ProjectID != "" || got[0].Text != "gitleaks ok" || got[0].TS.IsZero() {
		t.Errorf("event fields: %+v", got)
	}
}

func TestSubscribeReceives(t *testing.T) {
	db := openDB(t)
	ch, cancel := Subscribe()
	defer cancel()
	if err := Record(db, "backlog", "p1", "moved T-3"); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-ch:
		if e.Kind != "backlog" || e.ProjectID != "p1" || e.Text != "moved T-3" || e.ID == 0 || e.TS.IsZero() {
			t.Errorf("got %+v", e)
		}
		stored, _ := List(db, time.Time{}, 1)
		if len(stored) != 1 || stored[0].ID != e.ID || !stored[0].TS.Equal(e.TS) {
			t.Errorf("published %+v differs from stored %+v", e, stored)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no event")
	}
}

func TestCancelIdempotentAndCloses(t *testing.T) {
	ch, cancel := Subscribe()
	cancel()
	cancel()
	if _, ok := <-ch; ok {
		t.Error("channel not closed after cancel")
	}
	// Publishing after cancel must not panic.
	publish(Event{Kind: "x"})
}

func TestSlowSubscriberDoesNotBlock(t *testing.T) {
	db := openDB(t)
	slow, cancelSlow := Subscribe() // never read
	defer cancelSlow()
	fast, cancelFast := Subscribe()
	defer cancelFast()

	n := Buffer + 20
	done := make(chan struct{})
	go func() {
		for i := 0; i < n; i++ {
			if err := Record(db, "k", "", "t"); err != nil {
				t.Error(err)
			}
		}
		close(done)
	}()
	got := 0
	timeout := time.After(10 * time.Second)
	for got < n {
		select {
		case <-fast:
			got++
		case <-timeout:
			t.Fatalf("fast subscriber got %d of %d; Record blocked?", got, n)
		}
	}
	<-done
	if len(slow) != Buffer {
		t.Errorf("slow subscriber buffered %d, want %d (rest dropped)", len(slow), Buffer)
	}
}

func TestConcurrentRecordSubscribeRace(t *testing.T) {
	db := openDB(t)
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if err := Record(db, "k", "p", "t"); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for s := 0; s < 8; s++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				ch, cancel := Subscribe()
				select {
				case <-ch:
				default:
				}
				if i%2 == 0 {
					go cancel()
				}
				cancel()
			}
		}()
	}
	wg.Wait()
	if got, _ := List(db, time.Time{}, 0); len(got) != 200 {
		t.Errorf("stored %d events, want 200", len(got))
	}
}

func TestAfterAndMaxID(t *testing.T) {
	db := openDB(t)
	if id, err := MaxID(db); err != nil || id != 0 {
		t.Fatalf("empty MaxID = %d, %v", id, err)
	}
	var ids []int64
	for _, k := range []string{"a", "b", "c"} {
		// Same second for all: order must follow id, not ts.
		res, err := db.Exec(`INSERT INTO events (ts, kind, project_id, text) VALUES (100, ?, '', '')`, k)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		ids = append(ids, id)
	}
	if id, err := MaxID(db); err != nil || id != ids[2] {
		t.Fatalf("MaxID = %d, %v; want %d", id, err, ids[2])
	}
	cases := []struct {
		name  string
		after int64
		limit int
		want  []string
	}{
		{"all", 0, 0, []string{"a", "b", "c"}},
		{"after first", ids[0], 0, []string{"b", "c"}},
		{"limit", 0, 2, []string{"a", "b"}},
		{"none", ids[2], 0, nil},
	}
	for _, c := range cases {
		got, err := After(db, c.after, c.limit)
		if err != nil {
			t.Fatal(err)
		}
		var kinds []string
		for _, e := range got {
			kinds = append(kinds, e.Kind)
		}
		if strings.Join(kinds, ",") != strings.Join(c.want, ",") {
			t.Errorf("%s: got %v want %v", c.name, kinds, c.want)
		}
	}
}
