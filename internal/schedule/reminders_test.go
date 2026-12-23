package schedule

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/notify"
	"baton/internal/state"
)

func openDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestRemindersDeliverOnce(t *testing.T) {
	db := openDB(t)
	r, err := Add(db, Reminder{Text: "  renew\nthe cert ", Due: now.Add(time.Hour), By: "owner"}, now)
	if err != nil || r.Text != "renew the cert" {
		t.Fatalf("Add = %+v, %v", r, err)
	}
	var sent []string
	fail := true
	send := func(_, body string) error {
		if fail {
			return errors.New("offline")
		}
		sent = append(sent, body)
		return nil
	}
	m := Messenger{DB: db, Send: send}
	m.Deliver(now) // not due yet
	m.Deliver(now.Add(2 * time.Hour))
	if p, _ := Pending(db); len(p) != 1 {
		t.Fatalf("a failed send must stay pending: %v", p)
	}
	fail = false
	m.Deliver(now.Add(2*time.Hour + time.Minute))
	m.Deliver(now.Add(3 * time.Hour))
	if len(sent) != 1 || !strings.HasPrefix(sent[0], "renew the cert") {
		t.Fatalf("sent = %q", sent)
	}
	if p, _ := Pending(db); len(p) != 0 {
		t.Fatalf("pending = %v", p)
	}
}

func TestReminderRefusedAndCancelled(t *testing.T) {
	db := openDB(t)
	for _, r := range []Reminder{{Text: " ", Due: now.Add(time.Hour)}, {Text: "x", Due: now.Add(-time.Hour)}} {
		if _, err := Add(db, r, now); !errors.Is(err, ErrInvalid) {
			t.Errorf("Add(%+v) = %v", r, err)
		}
	}
	r, err := Add(db, Reminder{Text: "x", Due: now.Add(time.Hour)}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := Cancel(db, r.ID, now); err != nil {
		t.Fatal(err)
	}
	if err := Cancel(db, r.ID, now); !errors.Is(err, ErrNotFound) {
		t.Errorf("second Cancel = %v", err)
	}
	m := Messenger{DB: db, Send: func(string, string) error { t.Error("cancelled reminder sent"); return nil }}
	m.Deliver(now.Add(2 * time.Hour))
}

func TestHiddenReminderIsGeneric(t *testing.T) {
	db := openDB(t)
	if _, err := Add(db, Reminder{Text: "ship acme thing", Due: now.Add(time.Minute)}, now); err != nil {
		t.Fatal(err)
	}
	var body string
	m := Messenger{DB: db, Send: func(_, b string) error { body = b; return nil },
		Hidden: func(r Reminder) bool { return true }}
	m.Deliver(now.Add(time.Hour))
	if !strings.HasPrefix(body, Generic) {
		t.Fatalf("body = %q", body)
	}
}

// A reminder about a work project is only announced, so the sent ones stay readable for a while.
func TestSentRemindersStayReadable(t *testing.T) {
	db := openDB(t)
	for _, x := range []Reminder{{Text: "first", Due: now.Add(time.Minute)}, {Text: "second", Due: now.Add(time.Hour)}, {Text: "later", Due: now.Add(30 * 24 * time.Hour)}} {
		if _, err := Add(db, x, now); err != nil {
			t.Fatal(err)
		}
	}
	m := Messenger{DB: db, Send: func(string, string) error { return nil }}
	m.Deliver(now.Add(2 * time.Minute))
	m.Deliver(now.Add(2 * time.Hour))
	got, err := Sent(db, now.Add(3*time.Hour))
	if err != nil || len(got) != 2 || got[0].Text != "second" || got[1].Text != "first" {
		t.Fatalf("Sent = %+v, %v; want second, first", got, err)
	}
	if got, err := Sent(db, now.Add(8*24*time.Hour)); err != nil || len(got) != 0 {
		t.Fatalf("Sent a week later = %+v, %v", got, err)
	}
}

// A failed send waits longer each time and says why, without the sender's own words.
func TestReminderBackoffAndReason(t *testing.T) {
	db := openDB(t)
	if _, err := Add(db, Reminder{Text: "x", Due: now.Add(time.Minute)}, now); err != nil {
		t.Fatal(err)
	}
	tries := 0
	sendErr := errors.New("post https://hooks.example.com/SECRET: 500")
	m := Messenger{DB: db, Send: func(string, string) error { tries++; return sendErr }}
	at := now.Add(time.Minute)
	for _, step := range []struct {
		after time.Duration
		tries int
	}{{0, 1}, {29 * time.Second, 1}, {30 * time.Second, 2}, {89 * time.Second, 2}, {90 * time.Second, 3}} {
		m.Deliver(at.Add(step.after))
		if tries != step.tries {
			t.Fatalf("after %v: %d tries, want %d", step.after, tries, step.tries)
		}
	}
	for i := 1; i <= 20; i++ {
		m.Deliver(at.Add(time.Duration(i) * time.Hour * 2))
	}
	if got := tries; got != 23 || m.wait[1].delay != time.Hour {
		t.Fatalf("tries %d, delay %v", got, m.wait[1].delay)
	}
	p, err := Pending(db)
	if err != nil || len(p) != 1 || p[0].Failed == "" || strings.Contains(p[0].Failed, "SECRET") || strings.Contains(p[0].Failed, "example.com") {
		t.Fatalf("pending = %+v, %v", p, err)
	}
	sendErr = errors.Join(fmt.Errorf("telegram: %w", notify.ErrNotSet))
	m.Deliver(at.Add(100 * time.Hour))
	if p, _ := Pending(db); p[0].Failed != "no notification channel is set up" {
		t.Fatalf("reason = %q", p[0].Failed)
	}
}

// A mark that fails is repeated; the message is not.
func TestReminderMarkRetriedNotTheSend(t *testing.T) {
	db := openDB(t)
	if _, err := Add(db, Reminder{Text: "x", Due: now.Add(time.Minute)}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER nomark BEFORE UPDATE OF sent_at ON reminders BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	sends := 0
	m := Messenger{DB: db, Send: func(string, string) error { sends++; return nil }}
	m.Deliver(now.Add(time.Minute))
	m.Deliver(now.Add(2 * time.Minute))
	if _, err := db.Exec(`DROP TRIGGER nomark`); err != nil {
		t.Fatal(err)
	}
	m.Deliver(now.Add(3 * time.Minute))
	m.Deliver(now.Add(4 * time.Minute))
	if p, _ := Pending(db); sends != 1 || len(p) != 0 {
		t.Fatalf("sends = %d, pending %v", sends, p)
	}
}

func TestReminderLateAndCut(t *testing.T) {
	db := openDB(t)
	long := strings.Repeat("word ", 70)
	var sent []string
	m := Messenger{DB: db, Loc: prague, MaxRunes: 200, Send: func(_, b string) error { sent = append(sent, b); return nil }}
	for i, x := range []struct {
		text  string
		after time.Duration
	}{{"on time", time.Minute}, {"late", time.Hour}, {long, time.Hour}} {
		if _, err := Add(db, Reminder{Text: x.text, Due: now.Add(time.Minute)}, now); err != nil {
			t.Fatal(err)
		}
		m.Deliver(now.Add(time.Minute + x.after))
		if len(sent) != i+1 {
			t.Fatalf("sent %q", sent)
		}
	}
	due := " (was due 2026-12-22 20:01)"
	if sent[0] != "on time" || sent[1] != "late"+due {
		t.Errorf("sent %q", sent[:2])
	}
	if len([]rune(sent[2])) != 200 || !strings.HasSuffix(sent[2], "(the rest is in Baton)"+due) {
		t.Errorf("cut: %d %q", len([]rune(sent[2])), sent[2])
	}
}

// The work filter sees the message as it goes out, not only the text the owner wrote.
func TestHiddenSeesTheOutgoingMessage(t *testing.T) {
	db := openDB(t)
	if _, err := Add(db, Reminder{Text: "x", Item: "T-7", Due: now.Add(time.Minute)}, now); err != nil {
		t.Fatal(err)
	}
	var seen string
	m := Messenger{DB: db, Send: func(string, string) error { return nil }, Hidden: func(r Reminder) bool { seen = r.Text; return false }}
	m.Deliver(now.Add(time.Minute))
	if seen != "T-7: x" {
		t.Fatalf("filtered %q", seen)
	}
}
