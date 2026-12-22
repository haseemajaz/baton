package routines

import (
	"testing"
	"time"
)

func prague(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Prague")
	if err != nil {
		t.Skip("no tzdata: " + err.Error())
	}
	return loc
}

func at(loc *time.Location, y int, mo time.Month, d, h, m int) time.Time {
	return time.Date(y, mo, d, h, m, 0, 0, loc)
}

func TestNext(t *testing.T) {
	loc := prague(t)
	utc := func(y int, mo time.Month, d, h, m int) time.Time { return time.Date(y, mo, d, h, m, 0, 0, time.UTC) }
	daily := func(tm string) Schedule { return Schedule{Kind: Daily, Time: tm} }
	hourly := Schedule{Kind: Hourly, Time: "06:15", To: "23:15"}
	saturday := Schedule{Kind: Weekly, Weekday: 6, Time: "10:00"}
	tests := []struct {
		name  string
		s     Schedule
		after time.Time
		want  time.Time
	}{
		{"daily later today", daily("20:00"), at(loc, 2026, 12, 20, 12, 0), at(loc, 2026, 12, 20, 20, 0)},
		{"daily after today's slot goes to tomorrow", daily("20:00"), at(loc, 2026, 12, 20, 20, 0), at(loc, 2026, 12, 21, 20, 0)},
		{"daily strictly after", daily("20:00"), at(loc, 2026, 12, 20, 19, 59), at(loc, 2026, 12, 20, 20, 0)},
		{"hourly before the window", hourly, at(loc, 2026, 12, 20, 3, 0), at(loc, 2026, 12, 20, 6, 15)},
		{"hourly inside the window", hourly, at(loc, 2026, 12, 20, 9, 16), at(loc, 2026, 12, 20, 10, 15)},
		{"hourly at the end of the window", hourly, at(loc, 2026, 12, 20, 22, 30), at(loc, 2026, 12, 20, 23, 15)},
		{"hourly after the window goes to tomorrow", hourly, at(loc, 2026, 12, 20, 23, 15), at(loc, 2026, 12, 21, 6, 15)},
		{"hourly window whose end minute is earlier drops the last hour", Schedule{Kind: Hourly, Time: "06:45", To: "23:15"}, at(loc, 2026, 12, 20, 22, 50), at(loc, 2026, 12, 21, 6, 45)},
		{"weekly on the day, before the time", saturday, at(loc, 2026, 12, 19, 9, 0), at(loc, 2026, 12, 19, 10, 0)},
		{"weekly on the day, after the time", saturday, at(loc, 2026, 12, 19, 10, 0), at(loc, 2026, 12, 26, 10, 0)},
		{"weekly from another day", saturday, at(loc, 2026, 12, 20, 12, 0), at(loc, 2026, 12, 26, 10, 0)},
		{"weekly Sunday", Schedule{Kind: Weekly, Weekday: 0, Time: "08:00"}, at(loc, 2026, 12, 20, 9, 0), at(loc, 2026, 12, 27, 8, 0)},
		{"the zone decides the day: 23:30 UTC is already tomorrow in Prague", daily("00:10"), utc(2026, 12, 19, 23, 30), at(loc, 2026, 12, 21, 0, 10)},

		// Spring forward on 2027-03-28: 02:00 CET jumps to 03:00 CEST.
		{"daily 20:00 across the spring change is still 20:00 local", daily("20:00"), at(loc, 2027, 3, 27, 21, 0), at(loc, 2027, 3, 28, 20, 0)},
		{"the day before the change is 19:00 UTC, the day of it 18:00 UTC", daily("20:00"), utc(2027, 3, 27, 19, 0), utc(2027, 3, 28, 18, 0)},
		{"daily 02:30 in the gap happens at 03:30 CEST", daily("02:30"), at(loc, 2027, 3, 27, 12, 0), utc(2027, 3, 28, 1, 30)},
		{"hourly 02:15 in the gap collides with 03:15: one firing", Schedule{Kind: Hourly, Time: "00:15", To: "05:15"}, utc(2027, 3, 28, 0, 20), utc(2027, 3, 28, 1, 15)},
		{"hourly after the colliding slot goes on with 04:15", Schedule{Kind: Hourly, Time: "00:15", To: "05:15"}, utc(2027, 3, 28, 1, 15), utc(2027, 3, 28, 2, 15)},
		{"weekly Sunday 10:00 on the change day", Schedule{Kind: Weekly, Weekday: 0, Time: "10:00"}, at(loc, 2027, 3, 27, 12, 0), utc(2027, 3, 28, 8, 0)},

		// Fall back on 2026-10-25: 03:00 CEST returns to 02:00 CET, so 02:00-03:00 shows twice.
		{"daily 02:30 in the overlap happens once, at its first occurrence", daily("02:30"), at(loc, 2026, 10, 24, 12, 0), utc(2026, 10, 25, 0, 30)},
		{"after the first 02:30 the next one is tomorrow, not the repeat", daily("02:30"), utc(2026, 10, 25, 0, 30), at(loc, 2026, 10, 26, 2, 30)},
		{"daily 20:00 across the autumn change is still 20:00 local", daily("20:00"), at(loc, 2026, 10, 24, 21, 0), utc(2026, 10, 25, 19, 0)},
		{"hourly across the overlap: 02:15 fires at its first occurrence", Schedule{Kind: Hourly, Time: "00:15", To: "05:15"}, utc(2026, 10, 25, 0, 0), utc(2026, 10, 25, 0, 15)},
		{"hourly across the overlap: the repeated 02:15 is skipped, 03:15 CET follows", Schedule{Kind: Hourly, Time: "00:15", To: "05:15"}, utc(2026, 10, 25, 0, 15), utc(2026, 10, 25, 2, 15)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.s.Next(tc.after, loc)
			if !got.Equal(tc.want) {
				t.Errorf("Next(%v) = %v, want %v", tc.after.In(loc), got.In(loc), tc.want.In(loc))
			}
		})
	}
}

// Walking the schedule forward from a start never repeats an instant, never goes backwards and
// fires the expected number of times across both clock changes.
func TestNextWalk(t *testing.T) {
	loc := prague(t)
	tests := []struct {
		name       string
		s          Schedule
		from, to   time.Time
		wantFiring int
	}{
		{"hourly 06:15-23:15 over the spring change week", Schedule{Kind: Hourly, Time: "06:15", To: "23:15"}, at(loc, 2027, 3, 25, 0, 0), at(loc, 2027, 4, 1, 0, 0), 7 * 18},
		{"hourly over the clock hours of the change", Schedule{Kind: Hourly, Time: "00:15", To: "23:15"}, at(loc, 2027, 3, 28, 0, 0), at(loc, 2027, 3, 29, 0, 0), 23},
		{"hourly over the autumn change day has 24 firings, the repeated 02:15 counts once", Schedule{Kind: Hourly, Time: "00:15", To: "23:15"}, at(loc, 2026, 10, 25, 0, 0), at(loc, 2026, 10, 26, 0, 0), 24},
		{"daily over a year", Schedule{Kind: Daily, Time: "20:00"}, at(loc, 2026, 12, 20, 0, 0), at(loc, 2027, 12, 20, 0, 0), 365},
		{"weekly over a year", Schedule{Kind: Weekly, Weekday: 6, Time: "10:00"}, at(loc, 2026, 12, 20, 0, 0), at(loc, 2027, 12, 20, 0, 0), 52},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			prev := tc.from
			for cur := tc.s.Next(tc.from, loc); !cur.IsZero() && cur.Before(tc.to); cur = tc.s.Next(cur, loc) {
				if !cur.After(prev) {
					t.Fatalf("firing %v is not after %v", cur, prev)
				}
				prev = cur
				n++
			}
			if n != tc.wantFiring {
				t.Errorf("%d firings, want %d", n, tc.wantFiring)
			}
		})
	}
}

func TestScheduleValidate(t *testing.T) {
	tests := []struct {
		name string
		s    Schedule
		ok   bool
	}{
		{"daily", Schedule{Kind: Daily, Time: "20:00"}, true},
		{"daily single digit hour", Schedule{Kind: Daily, Time: "6:15"}, true},
		{"weekly", Schedule{Kind: Weekly, Weekday: 6, Time: "10:00"}, true},
		{"hourly", Schedule{Kind: Hourly, Time: "06:15", To: "23:15"}, true},
		{"hourly one slot", Schedule{Kind: Hourly, Time: "06:15", To: "06:15"}, true},
		{"unknown kind", Schedule{Kind: "monthly", Time: "10:00"}, false},
		{"no time", Schedule{Kind: Daily}, false},
		{"hour 24", Schedule{Kind: Daily, Time: "24:00"}, false},
		{"minute 60", Schedule{Kind: Daily, Time: "10:60"}, false},
		{"words", Schedule{Kind: Daily, Time: "noon"}, false},
		{"weekday 7", Schedule{Kind: Weekly, Weekday: 7, Time: "10:00"}, false},
		{"weekday -1", Schedule{Kind: Weekly, Weekday: -1, Time: "10:00"}, false},
		{"hourly without end", Schedule{Kind: Hourly, Time: "06:15"}, false},
		{"hourly window backwards", Schedule{Kind: Hourly, Time: "23:15", To: "06:15"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.s.Validate(); (err == nil) != tc.ok {
				t.Errorf("Validate() = %v, want ok=%v", err, tc.ok)
			}
		})
	}
	if got := (Schedule{Kind: Daily, Time: "xx"}).Next(time.Now(), time.UTC); !got.IsZero() {
		t.Errorf("an invalid schedule fires at %v", got)
	}
}
