package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestDispatchPauseResumeStatus(t *testing.T) {
	newHome(t)
	runOK(t, "scan")
	if out := runOK(t, "dispatch", "pause"); !strings.Contains(out, "paused") {
		t.Fatalf("pause: %s", out)
	}
	if out := runOK(t, "dispatch", "status"); !strings.Contains(out, "dispatcher: paused") || !strings.Contains(out, "of $50.00") {
		t.Fatalf("status: %s", out)
	}
	runOK(t, "dispatch", "resume")
	if out := runOK(t, "dispatch", "status", "--json"); !strings.Contains(out, `"Paused": false`) {
		t.Fatalf("status json: %s", out)
	}
	if out := runOK(t, "dispatch", "tick"); !strings.Contains(out, "nothing started") {
		t.Fatalf("tick: %s", out)
	}
}

func TestReviewCommandsWithoutRun(t *testing.T) {
	newHome(t)
	runOK(t, "scan")
	runOK(t, "track", "alpha")
	runOK(t, "add", "--project", "alpha", "--owner", "agent", "A task")
	var b bytes.Buffer
	for _, args := range [][]string{
		{"review", "alpha", "T-1"},
		{"merge", "alpha", "T-1"},
		{"discard", "alpha", "T-1", "--reason", "x"},
		{"sendback", "alpha", "T-1", "more tests"},
	} {
		if code := run(args, &b); code != 1 {
			t.Errorf("baton %v exited %d, want 1", args, code)
		}
	}
	if code := run([]string{"merge", "alpha"}, &b); code != 2 {
		t.Errorf("merge without ID exited %d, want 2", code)
	}
	if code := run([]string{"run", "alpha", "T-9"}, &b); code != 1 {
		t.Errorf("run of a missing item exited %d, want 1", code)
	}
}
