// Package routines runs scheduled agent work: a report or a plan per project, and the built-in
// daily digest. A routine is created and changed only in the browser by the owner (the web layer
// enforces the session); this package holds the model, the schedule, the store, the scheduler and
// what each kind does. Agent runs go through dispatch.Dispatcher.RunRoutine.
package routines

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// Kinds of routine.
const (
	KindReport = "report"
	KindPlan   = "plan"
	KindDigest = "digest"
)

// BuiltinDigest is the Builtin value of the daily digest.
const BuiltinDigest = "digest"

// Limits on what the owner can enter.
const (
	MaxRoutines     = 50
	MaxNameRunes    = 80
	MaxInstructions = 4000
	MaxReadyTarget  = 10
	MaxNewPerRun    = 5
	MaxRunCapUSD    = 50.0
	MaxDayCapUSD    = 200.0
	// DigestTime is when the built-in digest fires.
	DigestTime    = "20:00"
	maxModelRunes = 80
	defaultSize   = "m"
	// TagRoutine marks the tasks a plan routine filed.
	TagRoutine = "routine"
)

var modelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)

// Routine is one scheduled job.
type Routine struct {
	ID   int64
	Name string
	// Builtin is "digest" or "unused" for a built-in routine, "" for a routine the owner made.
	Builtin   string
	Kind      string
	ProjectID string
	Schedule  Schedule
	// Size picks the engine route and the default cap of a run (s, m, l); Model overrides a plain
	// Claude run's model ("" = the route's).
	Size, Model  string
	Instructions string
	// ReadyTarget, MaxNew and Autostart are the plan kind's: top the project's Ready queue up to
	// ReadyTarget tasks, at most MaxNew new tasks per run; Autostart files them without #held.
	ReadyTarget, MaxNew int
	Autostart           bool
	// MaxSize is the largest size (s, m, l) a plan routine lets the agent propose for a task it files.
	MaxSize string
	// CapRunUSD is the run's cap (0 = the size's cap); CapDayUSD bounds the day's runs of this routine (0 = only the global budget).
	CapRunUSD, CapDayUSD float64
	Paused               bool
	// NextRun is the next firing (zero when paused).
	NextRun          time.Time
	Created, Updated time.Time
	CreatedBy        string
}

// Input is what the owner edits: every field of a routine he can change.
type Input struct {
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	ProjectID    string   `json:"project_id"`
	Schedule     Schedule `json:"schedule"`
	Size         string   `json:"size"`
	Model        string   `json:"model"`
	Instructions string   `json:"instructions"`
	ReadyTarget  int      `json:"ready_target"`
	MaxNew       int      `json:"max_new"`
	Autostart    bool     `json:"autostart"`
	MaxSize      string   `json:"max_size"`
	CapRunUSD    float64  `json:"cap_run_usd"`
	CapDayUSD    float64  `json:"cap_day_usd"`
}

// Run states.
const (
	RunRunning = "running"
	RunDone    = "done"
	RunFailed  = "failed"
	RunSkipped = "skipped"
)

// Run origins.
const (
	OriginSchedule = "schedule"
	OriginMissed   = "missed"
	OriginManual   = "manual"
)

// Run is one firing of a routine.
type Run struct {
	ID, RoutineID int64
	State, Origin string
	Started       time.Time
	Ended         time.Time
	// RunID is the dispatcher run (runs table) of an agent routine.
	RunID  string
	USD    float64
	Reason string
	// Result is the report, the plan's outcome or the digest.
	Result string
	// Filed lists the tasks a plan filed ("T-12 Title" per line).
	Filed string
}

// ErrInvalid wraps every refusal of what the owner entered.
var ErrInvalid = errors.New("routine: invalid")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// Normalize trims and defaults the input in place.
func (in *Input) Normalize() {
	in.Name = strings.Join(strings.Fields(in.Name), " ")
	in.Kind = strings.ToLower(strings.TrimSpace(in.Kind))
	in.ProjectID = strings.TrimSpace(in.ProjectID)
	in.Model = strings.TrimSpace(in.Model)
	in.Size = strings.ToLower(strings.TrimSpace(in.Size))
	if in.Size == "" {
		in.Size = defaultSize
	}
	in.Instructions = strings.TrimSpace(in.Instructions)
	in.MaxSize = strings.ToLower(strings.TrimSpace(in.MaxSize))
	if in.MaxSize == "" {
		in.MaxSize = defaultSize
	}
	if in.Kind != KindPlan {
		in.ReadyTarget, in.MaxNew, in.Autostart = 0, 0, false
		in.MaxSize = defaultSize
	}
}

// Validate checks the fields that need no database. Call Normalize first.
func (in Input) Validate() error {
	switch {
	case in.Name == "":
		return invalid("a name is required")
	case len([]rune(in.Name)) > MaxNameRunes:
		return invalid("the name is at most %d characters", MaxNameRunes)
	case strings.IndexFunc(in.Name, unicode.IsControl) >= 0:
		return invalid("the name has control characters")
	case in.Kind != KindReport && in.Kind != KindPlan:
		return invalid("kind must be report or plan")
	case in.ProjectID == "":
		return invalid("pick a project")
	case in.Size != "s" && in.Size != "m" && in.Size != "l":
		return invalid("size must be s, m or l")
	case in.MaxSize != "s" && in.MaxSize != "m" && in.MaxSize != "l":
		return invalid("the largest task size is s, m or l")
	case in.Model != "" && (len([]rune(in.Model)) > maxModelRunes || !modelRe.MatchString(in.Model)):
		return invalid("the model name has characters a model id never has")
	case len([]rune(in.Instructions)) > MaxInstructions:
		return invalid("the instructions are at most %d characters", MaxInstructions)
	case strings.ContainsRune(in.Instructions, 0):
		return invalid("the instructions have a NUL character")
	case in.CapRunUSD < 0 || in.CapRunUSD > MaxRunCapUSD:
		return invalid("the per-run cap is between $0 and $%.0f", MaxRunCapUSD)
	case in.CapDayUSD < 0 || in.CapDayUSD > MaxDayCapUSD:
		return invalid("the per-day cap is between $0 and $%.0f", MaxDayCapUSD)
	case in.CapDayUSD > 0 && in.CapRunUSD > in.CapDayUSD:
		return invalid("the per-run cap cannot exceed the per-day cap")
	}
	if err := in.Schedule.Validate(); err != nil {
		return invalid("%v", err)
	}
	if in.Kind == KindPlan {
		switch {
		case in.ReadyTarget < 1 || in.ReadyTarget > MaxReadyTarget:
			return invalid("the Ready target is 1 to %d tasks", MaxReadyTarget)
		case in.MaxNew < 1 || in.MaxNew > MaxNewPerRun:
			return invalid("new tasks per run is 1 to %d", MaxNewPerRun)
		case in.MaxNew > in.ReadyTarget:
			return invalid("new tasks per run cannot exceed the Ready target")
		}
	}
	return nil
}
