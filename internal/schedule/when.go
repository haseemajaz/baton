// Package schedule is one-off scheduled work and reminders (T-79): the times a person writes
// ("02:00", "Friday"), the chat commands, the start time of an item and the reminder messages.
package schedule

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"baton/internal/backlog"
)

// Layout is how Baton writes a time: the Start-at note and its replies, in the spending time zone.
const Layout = backlog.StartLayout

// defaultHour is the time of a day named without one.
const defaultHour = 9

// ErrInvalid marks a request that cannot be done as written; its text says why.
var ErrInvalid = errors.New("invalid")

// maxAhead bounds how far ahead anything may be scheduled.
const maxAhead = 366 * 24 * time.Hour

var weekdays = map[string]time.Weekday{
	"monday": time.Monday, "tuesday": time.Tuesday, "wednesday": time.Wednesday, "thursday": time.Thursday,
	"friday": time.Friday, "saturday": time.Saturday, "sunday": time.Sunday,
	"pondělí": time.Monday, "pondeli": time.Monday, "úterý": time.Tuesday, "utery": time.Tuesday,
	"středu": time.Wednesday, "stredu": time.Wednesday, "středa": time.Wednesday, "čtvrtek": time.Thursday,
	"ctvrtek": time.Thursday, "pátek": time.Friday, "patek": time.Friday, "sobotu": time.Saturday,
	"sobota": time.Saturday, "neděli": time.Sunday, "nedeli": time.Sunday, "neděle": time.Sunday,
}

// Hours and minutes are elapsed time; days and weeks are calendar days, so a time keeps its hour
// across a daylight-saving change.
var units = map[string]time.Duration{
	"minute": time.Minute, "minutes": time.Minute, "min": time.Minute, "minut": time.Minute, "minuty": time.Minute, "minutu": time.Minute,
	"hour": time.Hour, "hours": time.Hour, "h": time.Hour, "hodin": time.Hour, "hodiny": time.Hour, "hodinu": time.Hour,
}

var dayUnits = map[string]int{
	"day": 1, "days": 1, "den": 1, "dny": 1, "dní": 1, "dni": 1,
	"week": 7, "weeks": 7, "týden": 7, "týdny": 7, "týdnů": 7, "tyden": 7, "tydny": 7, "tydnu": 7,
}

var (
	clockRe = regexp.MustCompile(`^(\d{1,2})(?::(\d{2}))?(am|pm|a\.m\.?|p\.m\.?)?$`)
	dateRe  = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// ParseWhen reads a point in the future from English or Czech words: "02:00", "5pm", "Friday at
// 14:00", "next Friday", "tomorrow", "in an hour", "za týden", "2026-12-31 18:00". A time without a
// day is its next occurrence, a day without a time is at 09:00, and a weekday is its next
// occurrence still ahead ("next Friday": never today).
func ParseWhen(s string, now time.Time, loc *time.Location) (time.Time, error) {
	bad := fmt.Errorf("%w: %q is not a time I understand (examples: 02:00, Friday, tomorrow 14:00, in 2 hours, 2026-12-31 18:00)", ErrInvalid, s)
	w := strings.Fields(strings.ToLower(s))
	for i := range w {
		w[i] = strings.TrimRight(w[i], ",:;")
	}
	now = now.In(loc)
	if len(w) > 1 && (w[0] == "in" || w[0] == "za") {
		t, ok := after(w[0], w[1:], now)
		if !ok {
			return time.Time{}, bad
		}
		return t, nil
	}
	prep := ""
	skip := func() {
		prep = ""
		if len(w) > 1 {
			switch w[0] {
			case "at", "on", "v", "ve", "o":
				prep, w = w[0], w[1:]
			}
		}
	}
	skip()
	if len(w) == 0 {
		return time.Time{}, bad
	}
	next := len(w) > 1 && (w[0] == "next" || w[0] == "příští" || w[0] == "pristi")
	if next {
		w = w[1:]
	}
	y, m, d := now.Date()
	day := time.Date(y, m, d, 0, 0, 0, 0, loc)
	const (
		noDay = iota
		fixedDay
		weekday
	)
	kind := noDay
	switch wd, isDay := weekdays[w[0]]; {
	case isDay:
		ahead := (int(wd) - int(now.Weekday()) + 7) % 7
		if next && ahead == 0 {
			ahead = 7
		}
		kind, day, w = weekday, day.AddDate(0, 0, ahead), w[1:]
	case next:
		return time.Time{}, bad
	case w[0] == "today" || w[0] == "dnes":
		kind, w = fixedDay, w[1:]
	case w[0] == "tomorrow" || w[0] == "zítra" || w[0] == "zitra":
		kind, day, w = fixedDay, day.AddDate(0, 0, 1), w[1:]
	case dateRe.MatchString(w[0]):
		t, err := time.ParseInLocation("2006-01-02", w[0], loc)
		if err != nil {
			return time.Time{}, bad
		}
		kind, day, w = fixedDay, t, w[1:]
	}
	hour, minute := defaultHour, 0
	if len(w) > 0 {
		if kind != noDay {
			skip()
		}
		var ok bool
		if hour, minute, ok = clock(w, prep); !ok {
			return time.Time{}, bad
		}
	} else if kind == noDay {
		return time.Time{}, bad
	}
	at := func(day time.Time) time.Time {
		y, m, d := day.Date()
		return time.Date(y, m, d, hour, minute, 0, 0, loc)
	}
	t := at(day)
	if !t.After(now) {
		switch kind {
		case noDay:
			t = at(day.AddDate(0, 0, 1))
		case weekday:
			t = at(day.AddDate(0, 0, 7))
		default:
			return time.Time{}, fmt.Errorf("%w: %s is in the past", ErrInvalid, t.Format(Layout))
		}
	}
	if t.Sub(now) > maxAhead {
		return time.Time{}, fmt.Errorf("%w: at most a year ahead", ErrInvalid)
	}
	return t, nil
}

// after reads what follows "in" or "za": "2 hours", "an hour", "hodinu", "týden".
func after(prep string, w []string, now time.Time) (time.Time, bool) {
	n := 1
	switch {
	case len(w) == 2 && prep == "in" && (w[0] == "a" || w[0] == "an"):
		w = w[1:]
	case len(w) == 2:
		var err error
		if n, err = strconv.Atoi(w[0]); err != nil || n < 1 {
			return time.Time{}, false
		}
		w = w[1:]
	case len(w) != 1 || prep != "za":
		return time.Time{}, false
	}
	if days := dayUnits[w[0]]; days != 0 {
		if n > int(maxAhead/(24*time.Hour))/days {
			return time.Time{}, false
		}
		return now.AddDate(0, 0, n*days).Truncate(time.Minute), true
	}
	u := units[w[0]]
	if u == 0 || time.Duration(n) > maxAhead/u {
		return time.Time{}, false
	}
	return now.Add(time.Duration(n) * u).Truncate(time.Minute), true
}

// clock reads "14:00", "5pm", "2:00 pm" and, after a preposition, a bare hour: "ve 14", "v 8". A
// bare "at 5" could mean the morning or the afternoon, so it is not read.
func clock(w []string, prep string) (hour, minute int, ok bool) {
	if len(w) == 2 {
		switch w[1] {
		case "am", "pm", "a.m.", "p.m.", "a.m", "p.m":
			w = []string{w[0] + w[1]}
		}
	}
	if len(w) == 2 && (prep == "v" || prep == "ve" || prep == "o") {
		switch w[1] {
		case "hodin", "hodiny", "hodinu", "h":
			w = w[:1]
		}
	}
	if len(w) != 1 {
		return 0, 0, false
	}
	c := clockRe.FindStringSubmatch(w[0])
	if c == nil {
		return 0, 0, false
	}
	hour, _ = strconv.Atoi(c[1])
	minute, _ = strconv.Atoi(c[2])
	switch {
	case c[3] != "":
		if hour < 1 || hour > 12 {
			return 0, 0, false
		}
		hour %= 12
		if c[3][0] == 'p' {
			hour += 12
		}
	case c[2] == "":
		bare := prep == "v" || prep == "ve" || prep == "o" || prep == "at" && (hour == 0 || hour > 12)
		if !bare {
			return 0, 0, false
		}
	}
	return hour, minute, hour < 24 && minute < 60
}
