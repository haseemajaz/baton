package schedule

import (
	"testing"
	"time"
)

var prague = mustZone("Europe/Prague")

func mustZone(n string) *time.Location {
	l, err := time.LoadLocation(n)
	if err != nil {
		panic(err)
	}
	return l
}

// now is Tuesday 2026-12-22 20:00 in Prague.
var now = time.Date(2026, 12, 22, 20, 0, 0, 0, prague)

func TestParseWhen(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"02:00", "2026-12-23 02:00"},
		{"at 02:00", "2026-12-23 02:00"},
		{"21:15", "2026-12-22 21:15"},
		{"Friday", "2026-12-25 09:00"},
		{"on friday at 14:30", "2026-12-25 14:30"},
		{"tuesday", "2026-12-29 09:00"},
		{"tomorrow", "2026-12-23 09:00"},
		{"tomorrow at 7:05", "2026-12-23 07:05"},
		{"today 23:00", "2026-12-22 23:00"},
		{"in 2 hours", "2026-12-22 22:00"},
		{"in 3 days", "2026-12-25 20:00"},
		{"2026-12-31", "2026-12-31 09:00"},
		{"2026-12-31 18:00", "2026-12-31 18:00"},
		{"v pátek", "2026-12-25 09:00"},
		{"zítra v 8:00", "2026-12-23 08:00"},
		{"za 30 minut", "2026-12-22 20:30"},
		{"ve 02:00", "2026-12-23 02:00"},
		{"5pm", "2026-12-23 17:00"},
		{"at 5pm", "2026-12-23 17:00"},
		{"2:00 pm", "2026-12-23 14:00"},
		{"at 2:00 p.m.", "2026-12-23 14:00"},
		{"12am", "2026-12-23 00:00"},
		{"ve 14", "2026-12-23 14:00"},
		{"v 8", "2026-12-23 08:00"},
		{"at 21", "2026-12-22 21:00"},
		{"v pátek ve 14", "2026-12-25 14:00"},
		{"zítra v 8", "2026-12-23 08:00"},
		{"in an hour", "2026-12-22 21:00"},
		{"za hodinu", "2026-12-22 21:00"},
		{"za týden", "2026-12-29 20:00"},
		{"next Friday", "2026-12-25 09:00"},
		{"next tuesday", "2026-12-29 09:00"},
		{"příští pátek v 10", "2026-12-25 10:00"},
		{"tomorrow, at 5pm:", "2026-12-23 17:00"},
	} {
		got, err := ParseWhen(c.in, now, prague)
		if err != nil || got.Format(Layout) != c.want {
			t.Errorf("ParseWhen(%q) = %v, %v; want %s", c.in, got.Format(Layout), err, c.want)
		}
	}
	for _, in := range []string{"", "soon", "2", "25:00", "today", "today 10:00", "2026-01-01", "2026-02-30", "in 0 hours", "in 9999 weeks", "at", "friday friday", "at 5", "8", "13pm", "in hour", "za", "next week", "tomorrow evening", "1 2pm"} {
		if got, err := ParseWhen(in, now, prague); err == nil {
			t.Errorf("ParseWhen(%q) = %v, want an error", in, got)
		}
	}
}

// A time Baton is not sure of is asked about, never guessed.
func TestParseCommandTimes(t *testing.T) {
	for _, c := range []struct{ in, want, text string }{
		{"remind me at 2:00 pm to call Bob", "2026-12-23 14:00", "call Bob"},
		{"remind me tomorrow at 5pm to call Bob", "2026-12-23 17:00", "call Bob"},
		{"připomeň mi v pátek ve 14 zavolat Petrovi", "2026-12-25 14:00", "zavolat Petrovi"},
		{"připomeň mi zítra v 8 zaplatit", "2026-12-23 08:00", "zaplatit"},
		{"remind me 5pm, call Bob", "2026-12-23 17:00", "call Bob"},
		{"remind me Friday: renew it", "2026-12-25 09:00", "renew it"},
		{"remind me in an hour to stretch", "2026-12-22 21:00", "stretch"},
		{"remind me Friday", "2026-12-25 09:00", ""},
		{"remind me tomorrow to send the report due Friday", "2026-12-23 09:00", "send the report due Friday"},
		{"remind me to call Bob on Friday at 14:00", "2026-12-25 14:00", "call Bob"},
		{"remind me tomorrow evening to pay", "", ""},
		{"remind me 14:00 tomorrow to pay", "", ""},
		{"remind me to send the report due Friday", "", ""},
		{"remind me to send the report due on Friday", "", ""},
		{"remind me tomorrow to pay at 17:00", "", ""},
		{"remind me tomorrow at 8 to pay", "", ""},
		{"remind me tomorrow to pay at 8", "", ""},
		{"remind me to call Bob at 8 sharp on Friday", "", ""},
		{"remind me Friday morning to pay", "", ""},
		{"remind me on Friday in the evening", "", ""},
		{"remind me next week to call at 17:00", "", ""},
		{"remind me to call on Friday morning at 10:00", "", ""},
		{"připomeň mi v pátek večer zavolat", "", ""},
		{"připomeň mi v 17 hodin zavolat", "2026-12-23 17:00", "zavolat"},
		{"připomeň mi zítra ve 14 h zavolat", "2026-12-23 14:00", "zavolat"},
		{"připomeň mi v pátek za týden zaplatit", "", ""},
		{"připomeň mi v pátek půl osmé zavolat", "", ""},
		{"remind me tomorrow half past 5pm to call", "", ""},
		{"remind me tomorrow after 5pm to call", "", ""},
		{"remind me quarter past 5pm", "", ""},
		{"remind me at 17:00 UTC to call", "", ""},
		{"remind me tomorrow 9-10 call Bob", "", ""},
		{"remind me to ship v 8", "", ""},
	} {
		got, ok := ParseCommand(c.in, now, prague)
		at := ""
		if got.When != "" {
			x, err := ParseWhen(got.When, now, prague)
			if err != nil {
				t.Errorf("%q: When %q: %v", c.in, got.When, err)
			}
			at = x.Format(Layout)
		}
		if !ok || at != c.want || c.want != "" && got.Text != c.text {
			t.Errorf("ParseCommand(%q) = %+v (%s); want %s %q", c.in, got, at, c.want, c.text)
		}
	}
}

// Days and weeks are calendar days: the hour stays across both daylight-saving changes.
func TestParseWhenDaylightSaving(t *testing.T) {
	for _, c := range []struct {
		now      time.Time
		in, want string
	}{
		{time.Date(2027, 3, 27, 9, 0, 0, 0, prague), "in 1 day", "2027-03-28 09:00"},
		{time.Date(2027, 3, 27, 9, 0, 0, 0, prague), "za týden", "2027-04-03 09:00"},
		{time.Date(2026, 10, 24, 9, 0, 0, 0, prague), "in 2 days", "2026-10-26 09:00"},
		{time.Date(2026, 10, 24, 9, 0, 0, 0, prague), "in a week", "2026-10-31 09:00"},
		{time.Date(2026, 10, 24, 9, 0, 0, 0, prague), "tomorrow 09:00", "2026-10-25 09:00"},
		{time.Date(2027, 3, 27, 9, 0, 0, 0, prague), "in 24 hours", "2027-03-28 10:00"},
	} {
		got, err := ParseWhen(c.in, c.now, prague)
		if err != nil || got.Format(Layout) != c.want {
			t.Errorf("ParseWhen(%q) at %s = %s, %v; want %s", c.in, c.now.Format(Layout), got.Format(Layout), err, c.want)
		}
	}
}

func TestParseCommand(t *testing.T) {
	for _, c := range []struct {
		in   string
		ok   bool
		want Command
	}{
		{"run T-5 at 02:00", true, Command{Verb: VerbRun, Item: "T-5", When: "at 02:00"}},
		{"Start t-12 tomorrow", true, Command{Verb: VerbRun, Item: "T-12", When: "tomorrow"}},
		{"spusť T-5 ve 02:00", true, Command{Verb: VerbRun, Item: "T-5", When: "ve 02:00"}},
		{"remind me Friday", true, Command{Verb: VerbRemind, When: "Friday"}},
		{"remind me Friday to renew the certificate", true, Command{Verb: VerbRemind, When: "Friday", Text: "renew the certificate"}},
		{"Remind me to call Bob tomorrow at 10:00.", true, Command{Verb: VerbRemind, When: "tomorrow at 10:00", Text: "call Bob"}},
		{"remind me about T-5 on friday", true, Command{Verb: VerbRemind, Item: "T-5", When: "on friday", Text: "about T-5"}},
		{"připomeň mi v pátek zaplatit fakturu", true, Command{Verb: VerbRemind, When: "v pátek", Text: "zaplatit fakturu"}},
		{"remind me to water the plants", true, Command{Verb: VerbRemind, Text: "water the plants"}},
		{"run T-5 at 5pm", true, Command{Verb: VerbRun, Item: "T-5", When: "at 5pm"}},
		{"run T-5", false, Command{}},
		{"run T-5 and tell me why it fails", false, Command{}},
		{"please fix the reminder bug", false, Command{}},
		// Questions are for the model, even when they end like a time.
		{"remind me what we decided about T-5", false, Command{}},
		{"remind me what happened on Friday", false, Command{}},
		{"Remind me how to deploy?", false, Command{}},
		{"připomeň mi, co bylo v pátek", false, Command{}},
	} {
		got, ok := ParseCommand(c.in, now, prague)
		if ok != c.ok || got != c.want {
			t.Errorf("ParseCommand(%q) = %+v, %v; want %+v, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}
