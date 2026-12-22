package routines

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule kinds.
const (
	Daily  = "daily"
	Weekly = "weekly"
	Hourly = "hourly"
)

// Schedule says when a routine fires, in wall-clock time of the zone Next is given.
//
//	daily:  every day at Time
//	weekly: every Weekday (0 = Sunday .. 6 = Saturday) at Time
//	hourly: at the minute of Time in every hour from Time to To (both ends included)
type Schedule struct {
	Kind    string `json:"kind"`
	Time    string `json:"time"`
	Weekday int    `json:"weekday,omitempty"`
	To      string `json:"to,omitempty"`
}

// hm is a wall-clock time of day.
type hm struct{ h, m int }

func (t hm) minutes() int { return t.h*60 + t.m }

func parseHM(s string) (hm, error) {
	h, m, ok := strings.Cut(s, ":")
	if !ok || len(h) == 0 || len(h) > 2 || len(m) != 2 {
		return hm{}, fmt.Errorf("time %q is not HH:MM", s)
	}
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return hm{}, fmt.Errorf("time %q is not HH:MM", s)
	}
	return hm{hh, mm}, nil
}

// Validate refuses a schedule Next could not use.
func (s Schedule) Validate() error {
	start, err := parseHM(s.Time)
	if err != nil {
		return err
	}
	switch s.Kind {
	case Daily:
	case Weekly:
		if s.Weekday < 0 || s.Weekday > 6 {
			return errors.New("weekday must be 0 (Sunday) to 6 (Saturday)")
		}
	case Hourly:
		end, err := parseHM(s.To)
		if err != nil {
			return fmt.Errorf("end of the window: %w", err)
		}
		if end.minutes() < start.minutes() {
			return errors.New("the window must end after it starts (it cannot cross midnight)")
		}
	default:
		return fmt.Errorf("schedule kind %q is not daily, weekly or hourly", s.Kind)
	}
	return nil
}

// Describe is the schedule in words for the UI and the audit event.
func (s Schedule) Describe() string {
	days := [...]string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
	switch s.Kind {
	case Daily:
		return "daily at " + s.Time
	case Weekly:
		if s.Weekday >= 0 && s.Weekday <= 6 {
			return days[s.Weekday] + "s at " + s.Time
		}
	case Hourly:
		return "hourly, " + s.Time + " to " + s.To
	}
	return "invalid schedule"
}

// slots are the wall-clock times of one day the schedule fires at.
func (s Schedule) slots() []hm {
	start, _ := parseHM(s.Time)
	if s.Kind != Hourly {
		return []hm{start}
	}
	end, _ := parseHM(s.To)
	var out []hm
	for h := start.h; h <= end.h; h++ {
		if t := (hm{h, start.m}); t.minutes() <= end.minutes() {
			out = append(out, t)
		}
	}
	return out
}

// Next is the first firing strictly after after, or the zero time when the schedule is invalid.
//
// Slots are wall-clock times in loc and DST is handled explicitly: a slot inside the spring gap
// (02:30 on the last Sunday of March) happens at the first instant after the gap, so two slots
// can land on one instant, which counts once; a slot inside the autumn overlap (02:30 on the last
// Sunday of October, which the clock shows twice) happens once, at its first occurrence.
func (s Schedule) Next(after time.Time, loc *time.Location) time.Time {
	if s.Validate() != nil {
		return time.Time{}
	}
	if loc == nil {
		loc = time.UTC
	}
	slots := s.slots()
	day := after.In(loc)
	// A week plus a day always holds a weekly firing; a leap of the wall clock never skips one.
	for i := 0; i <= 8; i++ {
		d := day.AddDate(0, 0, i)
		if s.Kind == Weekly && int(d.Weekday()) != s.Weekday {
			continue
		}
		for _, sl := range slots {
			if t := wallInstant(d.Year(), d.Month(), d.Day(), sl, loc); t.After(after) {
				return t
			}
		}
	}
	return time.Time{}
}

// wallInstant is the instant the wall clock of loc shows hh:mm on that date: the first one when
// the clock shows it twice, the first valid one after the gap when it never shows it.
func wallInstant(y int, mo time.Month, d int, t hm, loc *time.Location) time.Time {
	at := time.Date(y, mo, d, t.h, t.m, 0, 0, loc)
	// Go picks either instant of an overlap: take the earlier one if the hour before shows the same time.
	if prev := at.Add(-time.Hour); prev.Hour() == t.h && prev.Minute() == t.m && prev.Day() == d {
		return prev
	}
	return at
}
