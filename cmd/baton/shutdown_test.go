package main

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"baton/internal/satellite"
)

// boundedWait returns true when the wait ends in time and false, without hanging, when it does not.
func TestBoundedWait(t *testing.T) {
	if !boundedWait(func() {}, time.Second) {
		t.Error("an instant wait reported a timeout")
	}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	start := time.Now()
	if boundedWait(func() { <-release }, 50*time.Millisecond) {
		t.Error("a stuck wait reported success")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("a stuck wait held shutdown for %s", d)
	}
}

// serve.close waits for the satellite client's background commands, but only for a bounded time.
func TestServeCloseWaitsForTheClientBounded(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &serve{client: &satellite.Client{}}
	ran := false
	s.closers = append(s.closers, func(_ context.Context) error { ran = true; return nil })
	done := make(chan struct{})
	go func() { s.close(log); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("close hung with an idle client")
	}
	if !ran {
		t.Error("the closers did not run")
	}
}
