package safego

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func capture(t *testing.T) *[]Report {
	t.Helper()
	var mu sync.Mutex
	var got []Report
	SetReporter(func(r Report) {
		mu.Lock()
		got = append(got, r)
		mu.Unlock()
	})
	lastMu.Lock()
	lastSent = map[string]time.Time{}
	lastMu.Unlock()
	t.Cleanup(func() { SetReporter(nil) })
	return &got
}

func TestDoRecoversAndReports(t *testing.T) {
	got := capture(t)
	var cleaned any
	if !Do("worker", func() { panic("boom\nsecond line token=s3cret") }, func(v any) { cleaned = v }) {
		t.Fatal("panic not reported as a panic")
	}
	if len(*got) != 1 || (*got)[0].Name != "worker" || len((*got)[0].Stack) == 0 {
		t.Fatalf("reports %+v", *got)
	}
	// The alert carries the name only; the value (which may hold a secret) stays in the log.
	if m := (*got)[0].Message(); strings.Contains(m, "\n") || !strings.HasPrefix(m, "worker panicked") || strings.Contains(m, "boom") || strings.Contains(m, "s3cret") {
		t.Fatalf("message %q", m)
	}
	if cleaned != "boom\nsecond line token=s3cret" {
		t.Fatalf("onPanic got %v", cleaned)
	}
	if Do("fine", func() {}) {
		t.Fatal("a normal return counted as a panic")
	}
}

func TestDoSurvivesAPanickingReporterAndCleanup(t *testing.T) {
	SetReporter(func(Report) { panic("reporter") })
	t.Cleanup(func() { SetReporter(nil) })
	lastMu.Lock()
	lastSent = map[string]time.Time{}
	lastMu.Unlock()
	if !Do("x", func() { panic(1) }, func(any) { panic("cleanup") }) {
		t.Fatal("not recovered")
	}
}

func TestReportsAreThrottledPerName(t *testing.T) {
	got := capture(t)
	for range 5 {
		Do("loop", func() { panic("again") })
	}
	Do("other", func() { panic("x") })
	if len(*got) != 2 {
		t.Fatalf("%d reports, want 1 per name (2)", len(*got))
	}
}

func TestGoRunsInTheBackground(t *testing.T) {
	capture(t)
	done := make(chan any, 1)
	Go("bg", func() { panic("p") }, func(v any) { done <- v })
	select {
	case v := <-done:
		if v != "p" {
			t.Fatal(v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("onPanic never ran")
	}
}

func TestLoopRestartsAfterAPanicAndStopsOnReturn(t *testing.T) {
	capture(t)
	var n atomic.Int32
	LoopWith(context.Background(), "l", time.Millisecond, 4*time.Millisecond, func(context.Context) {
		if n.Add(1) < 3 {
			panic("again")
		}
	})
	if n.Load() != 3 {
		t.Fatalf("ran %d times, want 3 (two panics, then a normal return)", n.Load())
	}
}

func TestLoopStopsWithTheContext(t *testing.T) {
	capture(t)
	ctx, cancel := context.WithCancel(context.Background())
	var n atomic.Int32
	done := make(chan struct{})
	go func() {
		LoopWith(ctx, "l", time.Hour, time.Hour, func(context.Context) { n.Add(1); panic("x") })
		close(done)
	}()
	for n.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("loop did not stop while waiting to restart")
	}
}
