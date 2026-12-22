package planlimits

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// Window lengths in minutes.
const (
	fiveHourMin = 300
	weekMin     = 7 * 24 * 60
)

// statusInput is the part of Claude Code's status line input baton reads
// (https://code.claude.com/docs/en/statusline): rate_limits is present for
// Pro/Max subscribers, and each window may be absent.
type statusInput struct {
	RateLimits *struct {
		FiveHour *statusWindow `json:"five_hour"`
		SevenDay *statusWindow `json:"seven_day"`
	} `json:"rate_limits"`
}

type statusWindow struct {
	UsedPercentage *float64 `json:"used_percentage"`
	ResetsAt       unixTime `json:"resets_at"`
}

// unixTime accepts Unix seconds as a number or a string, or an RFC 3339 time.
type unixTime int64

func (u *unixTime) UnmarshalJSON(b []byte) error {
	var n float64
	if json.Unmarshal(b, &n) == nil {
		return u.set(n)
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		return u.set(v)
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return fmt.Errorf("resets_at %q: %w", s, err)
	}
	*u = unixTime(t.Unix())
	return nil
}

// Bounds of a Unix time in seconds; a value in milliseconds is converted.
const (
	maxUnixSec = 1e11 // year 5138
	maxUnixMs  = 1e14
)

// set stores n Unix seconds (or milliseconds), refusing NaN, infinities,
// negatives and values a float64 -> int64 conversion would saturate.
func (u *unixTime) set(n float64) error {
	switch {
	case math.IsNaN(n) || n < 0 || n >= maxUnixMs:
		return fmt.Errorf("resets_at %v: out of range", n)
	case n >= maxUnixSec:
		n /= 1000
	}
	*u = unixTime(n)
	return nil
}

// ParseStatusLine reads the rate limits from Claude Code's status line
// input. ok is false when the input has none (API-key users, or before the
// first response of a session).
func ParseStatusLine(b []byte, now time.Time) (Reading, bool, error) {
	var in statusInput
	if err := json.Unmarshal(b, &in); err != nil {
		return Reading{}, false, fmt.Errorf("status line input: %w", err)
	}
	if in.RateLimits == nil {
		return Reading{}, false, nil
	}
	r := Reading{Tool: ToolClaude, Via: ViaStatusLine, At: now.Unix()}
	add := func(name string, minutes int, w *statusWindow) {
		if w == nil || w.UsedPercentage == nil {
			return
		}
		r.Windows = append(r.Windows, Window{Name: name, UsedPct: *w.UsedPercentage, WindowMin: minutes, ResetsAt: int64(w.ResetsAt)})
	}
	add(WindowFiveHour, fiveHourMin, in.RateLimits.FiveHour)
	add(WindowWeekly, weekMin, in.RateLimits.SevenDay)
	if len(r.Windows) == 0 {
		return Reading{}, false, nil
	}
	return r, r.Valid(), nil
}

// codexLimits is the rate_limits object of a Codex token_count event:
// {"limit_id":"codex","primary":{"used_percent":14.0,"window_minutes":300,
// "resets_at":1797624962},"secondary":{...},"credits":{...}}. Older Codex
// versions send resets_in_seconds instead of resets_at.
type codexLimits struct {
	LimitID   string       `json:"limit_id"`
	Primary   *codexWindow `json:"primary"`
	Secondary *codexWindow `json:"secondary"`
}

type codexWindow struct {
	UsedPercent     *float64 `json:"used_percent"`
	WindowMinutes   int      `json:"window_minutes"`
	ResetsAt        unixTime `json:"resets_at"`
	ResetsInSeconds *float64 `json:"resets_in_seconds"`
}

// ParseCodex reads the rate_limits of a Codex token_count event taken at
// ts. ok is false when it holds no window.
func ParseCodex(raw json.RawMessage, ts time.Time) (Reading, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return Reading{}, false
	}
	var l codexLimits
	if json.Unmarshal(raw, &l) != nil {
		return Reading{}, false
	}
	r := Reading{Tool: ToolCodex, LimitID: l.LimitID, Via: ViaCodexLog, At: ts.Unix()}
	add := func(w *codexWindow, defMin int) {
		if w == nil || w.UsedPercent == nil {
			return
		}
		minutes := w.WindowMinutes
		if minutes <= 0 {
			minutes = defMin
		}
		reset := int64(w.ResetsAt)
		if in := w.ResetsInSeconds; reset == 0 && in != nil && *in >= 0 && *in <= float64(maxWindowMin*60) {
			reset = ts.Unix() + int64(*in)
		}
		r.Windows = append(r.Windows, Window{Name: windowName(minutes), UsedPct: *w.UsedPercent, WindowMin: minutes, ResetsAt: reset})
	}
	add(l.Primary, fiveHourMin)
	add(l.Secondary, weekMin)
	if len(r.Windows) == 0 || !r.Valid() {
		return Reading{}, false
	}
	return r, true
}

func windowName(minutes int) string {
	switch minutes {
	case fiveHourMin:
		return WindowFiveHour
	case weekMin:
		return WindowWeekly
	}
	if minutes%60 == 0 {
		return fmt.Sprintf("%dh", minutes/60)
	}
	return fmt.Sprintf("%dm", minutes)
}

// StatusFile is the file `baton statusline` writes in dir: the latest
// Claude reading, picked up by serve (ImportStatusFile).
func StatusFile(dir string) string { return filepath.Join(dir, "plan-limits", "claude.json") }

// WriteStatusFile replaces the status file atomically.
func WriteStatusFile(dir string, r Reading) error {
	path := StatusFile(dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".claude-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.Write(b)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(name)
		return werr
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// ImportStatusFile records the status file's reading as this machine's
// (a missing file is fine: no status line ran yet).
func ImportStatusFile(x Execer, dir string, now time.Time) error {
	b, err := os.ReadFile(StatusFile(dir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("plan limits: %w", err)
	}
	var r Reading
	if err := json.Unmarshal(b, &r); err != nil {
		return fmt.Errorf("plan limits: %s: %w", StatusFile(dir), err)
	}
	r.Source, r.Tool, r.Via = "", ToolClaude, ViaStatusLine
	if err := Record(x, r, now); err != nil && !errors.Is(err, ErrImplausible) {
		return err
	}
	return nil
}
