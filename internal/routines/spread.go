package routines

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
)

// Plan routines start at spread times so they do not all fire at once (T-72): 23 planners at 08:00
// started 40 runs within half an hour. A project's spread time is a 5-minute slot of 06:00-09:55
// picked by a hash of its id, moved on to the next free slot when another plan routine has it.
const (
	spreadFrom  = 6 * 60 // 06:00, in minutes
	spreadStep  = 5
	spreadSlots = 48 // 06:00 to 09:55
)

// SpreadTime is the project's preferred start time for a plan routine ("HH:MM").
func SpreadTime(projectID string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(projectID))
	return slotTime(int(h.Sum32() % spreadSlots))
}

func slotTime(slot int) string {
	m := spreadFrom + (slot%spreadSlots)*spreadStep
	return fmt.Sprintf("%02d:%02d", m/60, m%60)
}

// spreadable reports whether a routine takes part in spreading: a plan routine the owner made with a
// daily or weekly schedule (an hourly window has its own minute and a report its own time).
func spreadable(r Routine) bool {
	return r.Builtin == "" && r.Kind == KindPlan && (r.Schedule.Kind == Daily || r.Schedule.Kind == Weekly)
}

// days are the weekdays a schedule fires on: every day for daily, one for weekly. Two planners
// clash only when they start at the same time on a common day.
func days(sc Schedule) []int {
	if sc.Kind == Weekly {
		return []int{sc.Weekday}
	}
	return []int{0, 1, 2, 3, 4, 5, 6}
}

// occupancy is which (weekday, start time) pairs planners take.
type occupancy map[string]bool

func occKey(day int, t string) string { return fmt.Sprintf("%d %s", day, t) }

func (o occupancy) taken(sc Schedule, t string) bool {
	for _, d := range days(sc) {
		if o[occKey(d, t)] {
			return true
		}
	}
	return false
}

func (o occupancy) take(sc Schedule, t string) {
	for _, d := range days(sc) {
		o[occKey(d, t)] = true
	}
}

// freeTime is the first slot from the project's spread time where a planner on schedule sc meets no
// other, or the spread time itself when the window is full.
func freeTime(projectID string, sc Schedule, occ occupancy) string {
	want := SpreadTime(projectID)
	start := 0
	for i := range spreadSlots {
		if slotTime(i) == want {
			start = i
			break
		}
	}
	for i := range spreadSlots {
		if t := slotTime(start + i); !occ.taken(sc, t) {
			return t
		}
	}
	return want
}

// plannerTimes are the (day, time) pairs of the spreadable routines other than skip.
func plannerTimes(rs []Routine, skip int64) occupancy {
	occ := occupancy{}
	for _, r := range rs {
		if r.ID != skip && spreadable(r) {
			occ.take(r.Schedule, r.Schedule.Time)
		}
	}
	return occ
}

// fillSpreadTime gives a plan routine without a start time a free spread time (in place).
func (s *Service) fillSpreadTime(in *Input, self int64) error {
	if in.Kind != KindPlan || strings.TrimSpace(in.Schedule.Time) != "" || (in.Schedule.Kind != Daily && in.Schedule.Kind != Weekly) {
		return nil
	}
	rs, err := listRoutines(s.DB)
	if err != nil {
		return err
	}
	in.Schedule.Time = freeTime(strings.TrimSpace(in.ProjectID), in.Schedule, plannerTimes(rs, self))
	return nil
}

// SpreadChange is one plan routine that Spread moves.
type SpreadChange struct {
	RoutineID int64  `json:"routine_id"`
	Name      string `json:"name"`
	ProjectID string `json:"project_id"`
	From      string `json:"from"`
	To        string `json:"to"`
	// Describe is the new schedule in words.
	Describe string `json:"describe"`
	Paused   bool   `json:"paused"`
}

// SpreadPlan is the preview of Spread: what would move, and the digest that applies exactly it.
type SpreadPlan struct {
	Changes []SpreadChange `json:"changes"`
	Digest  string         `json:"digest"`
}

// ErrSpreadChanged refuses applying a preview that no longer matches the routines.
var ErrSpreadChanged = errors.New("routine: the routines changed since the preview; look at the preview again")

// SpreadPreview lists the plan routines that start at the same time as an older one on a common day
// (lowest id stays; weekly planners on different days do not clash) and the free spread time each
// would move to. Nothing changes.
func (s *Service) SpreadPreview() (SpreadPlan, error) {
	rs, err := listRoutines(s.DB)
	if err != nil {
		return SpreadPlan{}, err
	}
	slices.SortFunc(rs, func(a, b Routine) int { return int(a.ID - b.ID) })
	// claimed: what the routines that keep their time take (lowest id first); all: every planner's
	// current time too, so a move never lands on another planner's slot
	claimed, all := occupancy{}, plannerTimes(rs, 0)
	var out []SpreadChange
	for _, r := range rs {
		if !spreadable(r) {
			continue
		}
		if !claimed.taken(r.Schedule, r.Schedule.Time) {
			claimed.take(r.Schedule, r.Schedule.Time)
			continue
		}
		to := freeTime(r.ProjectID, r.Schedule, all)
		all.take(r.Schedule, to)
		claimed.take(r.Schedule, to)
		next := r.Schedule
		next.Time = to
		out = append(out, SpreadChange{RoutineID: r.ID, Name: r.Name, ProjectID: r.ProjectID, From: r.Schedule.Time, To: to,
			Describe: next.Describe(), Paused: r.Paused})
	}
	return SpreadPlan{Changes: out, Digest: spreadDigest(out)}, nil
}

func spreadDigest(cs []SpreadChange) string {
	if len(cs) == 0 {
		return ""
	}
	h := sha256.New()
	for _, c := range cs {
		fmt.Fprintf(h, "%d:%s>%s;", c.RoutineID, c.From, c.To)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// SpreadApply moves the routines of the preview whose digest is given, for who (the browser's
// passkey session or the CLI on the server), and audits each move. Only the start time changes;
// a paused routine stays paused. It returns how many moved.
func (s *Service) SpreadApply(who, digest string) (int, error) {
	s.spreadMu.Lock()
	defer s.spreadMu.Unlock()
	pv, err := s.SpreadPreview()
	if err != nil {
		return 0, err
	}
	if digest == "" || pv.Digest != digest {
		return 0, ErrSpreadChanged
	}
	now := s.now()
	for _, c := range pv.Changes {
		cur, err := getRoutine(s.DB, c.RoutineID)
		if err != nil {
			return 0, err
		}
		cur.Schedule.Time, cur.Updated = c.To, now
		if !cur.Paused {
			cur.NextRun = cur.Schedule.Next(now, s.loc())
		}
		if err := updateRoutine(s.DB, cur); err != nil {
			return 0, err
		}
		s.audit(who, cur.ProjectID, fmt.Sprintf("routine %d %q re-timed from %s to %s (spread)", cur.ID, cur.Name, c.From, c.To))
	}
	return len(pv.Changes), nil
}
