package alerts

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/events"
	"baton/internal/notify"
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

type sent struct{ title, body string }

func TestReportAndResolve(t *testing.T) {
	db := openDB(t)
	var got []sent
	now := time.Unix(1_800_000_000, 0)
	s := Service{DB: db, Now: func() time.Time { return now }, Send: notify.SenderFunc(func(title, body string) error {
		got = append(got, sent{title, body})
		return nil
	})}

	if err := s.Report("unit:baton-backup.service", "backup failed"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	if err := s.Report("unit:baton-backup.service", "backup failed again"); err != nil {
		t.Fatal(err)
	}
	act, err := Active(db)
	if err != nil || len(act) != 1 {
		t.Fatalf("active = %v, %v", act, err)
	}
	if act[0].Message != "backup failed again" || !act[0].Since.Equal(time.Unix(1_800_000_000, 0)) {
		t.Fatalf("a repeated report keeps Since and takes the new message: %+v", act[0])
	}
	if len(got) != 2 || got[0].title != "Baton problem" {
		t.Fatalf("every report notifies: %v", got)
	}
	evs, _ := events.List(db, time.Time{}, 0)
	if len(evs) != 2 || evs[0].Kind != KindAlert || !strings.Contains(evs[0].Text, "unit:baton-backup.service") {
		t.Fatalf("events = %+v", evs)
	}

	ok, err := s.Resolve("unit:baton-backup.service", "backup is fine")
	if err != nil || !ok {
		t.Fatalf("resolve = %v, %v", ok, err)
	}
	if act, _ := Active(db); len(act) != 0 {
		t.Fatalf("still active: %v", act)
	}
	if len(got) != 3 || got[2].title != "Baton recovered" {
		t.Fatalf("resolve notifies once: %v", got)
	}
	ok, err = s.Resolve("unit:baton-backup.service", "again")
	if err != nil || ok || len(got) != 3 {
		t.Fatalf("clearing nothing must be silent: %v %v %v", ok, err, got)
	}
}

// Telegram not configured (or down): the alert is still recorded and nothing fails.
func TestReportSurvivesFailingNotifier(t *testing.T) {
	db := openDB(t)
	s := Service{DB: db, Send: notify.SenderFunc(func(_, _ string) error { return errors.New("telegram: bot token not set") })}
	if err := s.Report("unit:baton.service", "baton is down"); err != nil {
		t.Fatalf("notifier error leaked: %v", err)
	}
	if act, _ := Active(db); len(act) != 1 {
		t.Fatalf("alert not recorded: %v", act)
	}
	if err := (Service{DB: db}).Report("unit:x", "no notifier at all"); err != nil {
		t.Fatal(err)
	}
}

func TestReportCleansInput(t *testing.T) {
	db := openDB(t)
	s := Service{DB: db}
	long := strings.Repeat("x", 1000)
	if err := s.Report("n", "line one\nline\ttwo\x00 "+long); err != nil {
		t.Fatal(err)
	}
	act, _ := Active(db)
	if strings.ContainsAny(act[0].Message, "\n\t\x00") || len([]rune(act[0].Message)) > maxMessage {
		t.Fatalf("message not cleaned: %q", act[0].Message)
	}
	if err := s.Report("  ", "x"); err == nil {
		t.Fatal("an empty name must be refused")
	}
}

// A broken database is when an alert matters most: Telegram is still told, and the
// error says the alert was not recorded.
func TestReportNotifiesWhenRecordingFails(t *testing.T) {
	var got []sent
	send := notify.SenderFunc(func(title, body string) error { got = append(got, sent{title, body}); return nil })

	if err := (Service{Send: send}).Report("unit:baton.service", "baton failed"); err == nil || !strings.Contains(err.Error(), "no database") {
		t.Fatalf("nil DB: err = %v", err)
	}
	db := openDB(t)
	if _, err := db.Exec(`DROP TABLE ops_alerts`); err != nil {
		t.Fatal(err)
	}
	if err := (Service{DB: db, Send: send}).Report("unit:baton.service", "baton failed"); err == nil || !strings.Contains(err.Error(), "record alert") {
		t.Fatalf("broken table: err = %v", err)
	}
	if len(got) != 2 || got[0].body != "baton failed" {
		t.Fatalf("both must have been sent: %v", got)
	}
}

func TestThrottle(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	th := &Throttle{Path: filepath.Join(t.TempDir(), "t.json"), Every: time.Hour, Now: func() time.Time { return now }}
	if !th.Allow("a") || th.Allow("a") {
		t.Fatal("first send passes, the repeat within the hour does not")
	}
	if fi, err := os.Stat(th.Path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("throttle file: %v %v, want mode 0600", fi, err)
	}
	if !th.Allow("b") {
		t.Fatal("another key is independent")
	}
	now = now.Add(59 * time.Minute)
	if th.Allow("a") {
		t.Fatal("still inside the hour")
	}
	now = now.Add(2 * time.Minute)
	if !th.Allow("a") {
		t.Fatal("after the hour it may send again")
	}
	// Another process (a new Throttle on the same file) sees the same state.
	other := &Throttle{Path: th.Path, Every: time.Hour, Now: func() time.Time { return now }}
	if other.Allow("a") {
		t.Fatal("the state is in the file, not in memory")
	}
	// A damaged file throttles nothing; an unwritable one never silences an alert.
	if err := os.WriteFile(th.Path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !th.Allow("a") {
		t.Fatal("damaged file")
	}
	if !(&Throttle{Path: filepath.Join(t.TempDir(), "no", "such", "dir", "t.json"), Every: time.Hour}).Allow("a") {
		t.Fatal("unwritable file must send")
	}
	if !(*Throttle)(nil).Allow("a") {
		t.Fatal("no throttle, no limit")
	}
}

// With the database broken the timer calls Report every 5 minutes: Telegram hears of it once an hour.
func TestReportThrottlesOnlyWhenNotRecorded(t *testing.T) {
	var n int
	send := notify.SenderFunc(func(_, _ string) error { n++; return nil })
	now := time.Unix(1_800_000_000, 0)
	th := &Throttle{Path: filepath.Join(t.TempDir(), "t.json"), Every: time.Hour, Now: func() time.Time { return now }}
	broken := Service{Send: send, Throttle: th}
	for range 12 { // an hour of 5-minute runs
		_ = broken.Report("unit:baton-health.service", "baton-health failed")
		now = now.Add(5 * time.Minute)
	}
	if n != 1 {
		t.Fatalf("12 reports with no database sent %d messages, want 1", n)
	}
	now = now.Add(time.Hour)
	_ = broken.Report("unit:baton-health.service", "baton-health failed")
	if n != 2 {
		t.Fatalf("the next hour sends again: %d", n)
	}
	healthy := Service{DB: openDB(t), Send: send, Throttle: th}
	for i := 0; i < 3; i++ {
		if err := healthy.Report("unit:baton.service", "baton failed"); err != nil {
			t.Fatal(err)
		}
	}
	if n != 5 {
		t.Fatalf("recorded alerts are never throttled: %d", n)
	}
}

func TestPanicKey(t *testing.T) {
	for in, want := range map[string]string{
		"dispatch run r-1797713486-509b4f": "panic:dispatch-run",
		"http handler":                     "panic:http-handler",
		"serve loop 3":                     "panic:serve-loop",
		"Telegram message":                 "panic:telegram-message",
	} {
		if got := PanicKey(in); got != want {
			t.Errorf("PanicKey(%q) = %q, want %q", in, got, want)
		}
		if !strings.HasPrefix(PanicKey(in), PanicPrefix) {
			t.Errorf("%q lacks the prefix", in)
		}
	}
	// The same place always raises the same alert, whatever the digits.
	if PanicKey("dispatch run r-1") != PanicKey("dispatch run r-2") {
		t.Error("run ids make new panic alerts")
	}
	if len(PanicKey(strings.Repeat("abc ", 50))) > len(PanicPrefix)+41 {
		t.Error("key not bounded")
	}
}

func TestExpirePrefix(t *testing.T) {
	db := openDB(t)
	now := time.Unix(1_800_000_000, 0)
	var notified int
	s := Service{DB: db, Now: func() time.Time { return now }, Send: notify.SenderFunc(func(string, string) error { notified++; return nil })}
	_ = s.Report("panic:old", "x panicked")
	_ = s.Report("unit:old", "a unit is down")
	now = now.Add(30 * time.Hour)
	_ = s.Report("panic:new", "y panicked")
	before := notified
	n, err := ExpirePrefix(db, PanicPrefix, 24*time.Hour, now)
	if err != nil || n != 1 {
		t.Fatalf("expired %d (%v), want 1", n, err)
	}
	list, _ := Active(db)
	var names []string
	for _, a := range list {
		names = append(names, a.Name)
	}
	if strings.Join(names, ",") != "unit:old,panic:new" && strings.Join(names, ",") != "panic:new,unit:old" {
		t.Fatalf("left %v: only the old panic alert goes, other prefixes and fresh ones stay", names)
	}
	if notified != before {
		t.Error("expiring sent a message")
	}
}
