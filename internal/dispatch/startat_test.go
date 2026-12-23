package dispatch

import (
	"testing"
	"time"

	"baton/internal/backlog"
)

func TestStartOrder(t *testing.T) {
	now := time.Date(2026, 12, 23, 2, 0, 0, 0, time.UTC)
	c := func(num, prio int, start string) Candidate {
		it := backlog.Item{Num: num}
		if start != "" {
			it.Notes = []backlog.Note{{Key: backlog.KeyStartAt, Text: start}}
		}
		return Candidate{Priority: prio, item: it}
	}
	scheduled, urgent := c(9, 0, "2026-12-23 02:00"), c(1, 1, "")
	if compareCandidates(time.UTC, now)(scheduled, urgent) >= 0 {
		t.Error("a task scheduled for now goes before the rest of the queue")
	}
	// Long past its time it is an ordinary task again (a send-back must not jump the queue forever).
	if compareCandidates(time.UTC, now.Add(48*time.Hour))(scheduled, urgent) <= 0 {
		t.Error("an old start time still jumps the queue")
	}
}
