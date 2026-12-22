// Package spending holds the dispatcher's spending limits: the daily agent
// budget (pooled across the VM and the Mac), the per-run caps by size, the
// Codex runs per day and an optional monthly budget. The config's
// [dispatch] values are the defaults; the owner's override from the browser
// lives in the settings table, and a satellite uses the values the server
// sent, so both sides obey one pool. Money is API-equivalent USD.
package spending

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/settings"
	"baton/internal/state"
)

// Settings keys.
const (
	// KeyOverride holds the owner's override (JSON Limits).
	KeyOverride = "spending_limits"
	// KeyServer holds the server's effective limits on a satellite (JSON Stored).
	KeyServer = "spending_limits_server"
)

// Sane maximums: a typo must not open the pool wide.
const (
	MaxDailyUSD   = 1000
	MaxMonthlyUSD = 20000
	MaxCodexRuns  = 200
)

// MonthlyWarnPct is the share of the monthly budget that raises a warning.
const MonthlyWarnPct = 80

// Sizes are the run sizes with a cap.
var Sizes = []string{"s", "m", "l"}

// Sources of the effective limits.
const (
	SourceConfig   = "config"   // the [dispatch] defaults
	SourceOverride = "override" // set in the browser on this machine
	SourceServer   = "server"   // satellite: sent by the server
)

// Limits are the spending limits. MonthlyUSD 0 means no monthly budget and ProjectDailyUSD 0 no
// per-project daily cap; ProjectUSD overrides that cap for named projects (project id -> USD).
type Limits struct {
	DailyUSD        float64            `json:"daily_usd"`
	CapUSD          map[string]float64 `json:"cap_usd"`
	CodexRunsPerDay int                `json:"codex_runs_per_day"`
	MonthlyUSD      float64            `json:"monthly_usd"`
	ProjectDailyUSD float64            `json:"project_daily_usd"`
	ProjectUSD      map[string]float64 `json:"project_usd,omitempty"`
}

// ProjectDaily is what one project's runs may spend per day (the override, else the default; 0 = no cap).
func (l Limits) ProjectDaily(projectID string) float64 {
	if v, ok := l.ProjectUSD[projectID]; ok {
		return v
	}
	return l.ProjectDailyUSD
}

// Stored is the server's limits as a satellite keeps them.
type Stored struct {
	Limits
	Received int64 `json:"received"` // Unix seconds
}

// Defaults are the config's values.
func Defaults(cfg config.Config) Limits {
	return Limits{DailyUSD: cfg.Dispatch.DailyUSD, CapUSD: maps.Clone(cfg.Dispatch.CapUSD), CodexRunsPerDay: cfg.Dispatch.CodexRunsPerDay,
		MonthlyUSD: cfg.Dispatch.MonthlyUSD, ProjectDailyUSD: cfg.Dispatch.ProjectDailyUSD}
}

// Cap is the per-run cap of a size (0 for an unknown size).
func (l Limits) Cap(size string) float64 { return l.CapUSD[size] }

// MinCap is the smallest per-run cap.
func (l Limits) MinCap() float64 {
	m := 0.0
	for _, v := range l.CapUSD {
		if m == 0 || v < m {
			m = v
		}
	}
	return m
}

// Validate checks the ranges: nothing negative, every size capped above 0
// and at most the daily budget, a monthly budget of 0 (off) or at least the
// daily one, and the sane maximums.
func (l Limits) Validate() error {
	var errs []error
	switch {
	case l.DailyUSD < 0:
		errs = append(errs, errors.New("daily budget must not be negative"))
	case l.DailyUSD > MaxDailyUSD:
		errs = append(errs, fmt.Errorf("daily budget must be at most $%d", MaxDailyUSD))
	}
	for _, s := range Sizes {
		v, ok := l.CapUSD[s]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("cap for size %s is missing", s))
		case v <= 0:
			errs = append(errs, fmt.Errorf("cap for size %s must be above 0", s))
		case v > l.DailyUSD:
			errs = append(errs, fmt.Errorf("cap for size %s ($%.2f) must not exceed the daily budget ($%.2f)", s, v, l.DailyUSD))
		}
	}
	for s := range l.CapUSD {
		if s != "s" && s != "m" && s != "l" {
			errs = append(errs, fmt.Errorf("unknown size %q: want s, m or l", s))
		}
	}
	switch {
	case l.CodexRunsPerDay < 0:
		errs = append(errs, errors.New("codex runs per day must not be negative"))
	case l.CodexRunsPerDay > MaxCodexRuns:
		errs = append(errs, fmt.Errorf("codex runs per day must be at most %d", MaxCodexRuns))
	}
	switch {
	case l.ProjectDailyUSD < 0:
		errs = append(errs, errors.New("per-project daily budget must not be negative"))
	case l.ProjectDailyUSD > l.DailyUSD && l.ProjectDailyUSD > 0:
		errs = append(errs, fmt.Errorf("per-project daily budget ($%.2f) must not exceed the daily budget ($%.2f)", l.ProjectDailyUSD, l.DailyUSD))
	}
	for id, v := range l.ProjectUSD {
		if strings.TrimSpace(id) == "" || v < 0 || v > MaxDailyUSD {
			errs = append(errs, fmt.Errorf("per-project budget of %q: want 0 to %d", id, MaxDailyUSD))
		}
	}
	switch {
	case l.MonthlyUSD < 0:
		errs = append(errs, errors.New("monthly budget must not be negative"))
	case l.MonthlyUSD > MaxMonthlyUSD:
		errs = append(errs, fmt.Errorf("monthly budget must be at most $%d", MaxMonthlyUSD))
	case l.MonthlyUSD > 0 && l.MonthlyUSD < l.DailyUSD:
		errs = append(errs, fmt.Errorf("monthly budget ($%.2f) must be 0 (off) or at least the daily budget ($%.2f)", l.MonthlyUSD, l.DailyUSD))
	}
	return errors.Join(errs...)
}

// Effective returns the limits in force and where they come from: on a
// satellite the server's values once it sent them, otherwise the owner's
// override, otherwise the config. An unreadable or invalid stored value is
// skipped (the next source applies).
func Effective(db *state.DB, cfg config.Config) (Limits, string) {
	if cfg.Role == config.RoleSatellite {
		if st, ok := ServerLimits(db); ok {
			return st.Limits, SourceServer
		}
	}
	if l, ok := Override(db); ok {
		if !hasProjectCap(settings.Get(db, KeyOverride, "")) {
			// Saved before T-56: it knew neither limit, so both take their defaults (a monthly 0 in it was
			// the old default "none", not a choice; one saved since keeps whatever the owner set, even 0).
			l.ProjectDailyUSD = cfg.Dispatch.ProjectDailyUSD
			if l.MonthlyUSD == 0 && cfg.Dispatch.MonthlyUSD >= l.DailyUSD {
				l.MonthlyUSD = cfg.Dispatch.MonthlyUSD
			}
		}
		return l, SourceOverride
	}
	return Defaults(cfg), SourceConfig
}

// Override returns the owner's override (false when none or invalid).
func Override(db *state.DB) (Limits, bool) {
	return load[Limits](db, KeyOverride, func(l Limits) error { return l.Validate() })
}

// hasProjectCap reports whether a stored limits value names the per-project cap (an override
// saved before the cap existed does not, and then takes the default).
func hasProjectCap(raw string) bool { return strings.Contains(raw, `"project_daily_usd"`) }

// ServerLimits returns the server's limits a satellite stored.
func ServerLimits(db *state.DB) (Stored, bool) {
	return load[Stored](db, KeyServer, func(s Stored) error { return s.Validate() })
}

func load[T any](db *state.DB, key string, valid func(T) error) (T, bool) {
	var v T
	raw := settings.Get(db, key, "")
	if raw == "" || json.Unmarshal([]byte(raw), &v) != nil || valid(v) != nil {
		var zero T
		return zero, false
	}
	return v, true
}

// SetOverride validates and stores the owner's override.
func SetOverride(db *state.DB, l Limits) error {
	if err := l.Validate(); err != nil {
		return err
	}
	return store(db, KeyOverride, l)
}

// ClearOverride removes the override: the config defaults apply again.
func ClearOverride(db *state.DB) error {
	if _, err := db.Exec(`DELETE FROM settings WHERE key = ?`, KeyOverride); err != nil {
		return fmt.Errorf("clear spending override: %w", err)
	}
	return nil
}

// StoreServer keeps the server's effective limits on a satellite. Invalid
// values are refused, so the previous ones stay in force.
func StoreServer(db *state.DB, l Limits, now time.Time) error {
	if err := l.Validate(); err != nil {
		return fmt.Errorf("server spending limits: %w", err)
	}
	return store(db, KeyServer, Stored{Limits: l, Received: now.Unix()})
}

func store(db *state.DB, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("spending limits: %w", err)
	}
	return settings.Set(db, key, string(b))
}

// Diff describes what changed between two limits ("" when nothing did).
func Diff(old, cur Limits) string {
	var out string
	add := func(name string, a, b float64, money bool) {
		if a == b {
			return
		}
		if out != "" {
			out += ", "
		}
		if money {
			out += fmt.Sprintf("%s $%.2f -> $%.2f", name, a, b)
		} else {
			out += fmt.Sprintf("%s %.0f -> %.0f", name, a, b)
		}
	}
	add("daily", old.DailyUSD, cur.DailyUSD, true)
	for _, s := range Sizes {
		add("cap "+s, old.CapUSD[s], cur.CapUSD[s], true)
	}
	add("codex runs/day", float64(old.CodexRunsPerDay), float64(cur.CodexRunsPerDay), false)
	add("monthly", old.MonthlyUSD, cur.MonthlyUSD, true)
	add("per project daily", old.ProjectDailyUSD, cur.ProjectDailyUSD, true)
	for _, id := range slices.Sorted(maps.Keys(mergeKeys(old.ProjectUSD, cur.ProjectUSD))) {
		add("project "+id, old.ProjectUSD[id], cur.ProjectUSD[id], true)
	}
	return out
}

func mergeKeys(a, b map[string]float64) map[string]bool {
	m := map[string]bool{}
	for k := range a {
		m[k] = true
	}
	for k := range b {
		m[k] = true
	}
	return m
}

// KeyZoneServer holds, on a satellite, the zone the server counts months in.
const KeyZoneServer = "spending_zone_server"

// Location is the zone the daily and monthly budgets count days and months in: on a satellite
// the server's (so both sides agree on when a month starts), else dispatch.time_zone, else the
// host's own zone, else UTC. An unknown name falls back to the host's zone, then UTC.
func Location(db *state.DB, cfg config.Config) *time.Location {
	name := cfg.TimeZoneName()
	if cfg.Role == config.RoleSatellite {
		if v := settings.Get(db, KeyZoneServer, ""); v != "" {
			name = v
		}
	}
	for _, n := range []string{name, config.HostTimeZone(), config.DefaultTimeZone} {
		if n == "" {
			continue
		}
		if loc, err := time.LoadLocation(n); err == nil {
			return loc
		}
	}
	return time.UTC
}

// ZoneName is the configured zone's name as the server shares it.
func ZoneName(cfg config.Config) string { return cfg.TimeZoneName() }

// StoreServerZone keeps the zone the server shared (satellite role); an
// unknown name is refused and the previous one stays.
func StoreServerZone(db *state.DB, name string) error {
	if _, err := time.LoadLocation(name); err != nil {
		return fmt.Errorf("server time zone %q: %w", name, err)
	}
	if settings.Get(db, KeyZoneServer, "") == name {
		return nil
	}
	return settings.Set(db, KeyZoneServer, name)
}

// MonthOf is t's month ("2006-01") in loc.
func MonthOf(t time.Time, loc *time.Location) string { return t.In(loc).Format("2006-01") }

// StartOfMonth is midnight of the first day of t's month in loc.
func StartOfMonth(t time.Time, loc *time.Location) time.Time {
	y, m, _ := t.In(loc).Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, loc)
}

// DayOf is t's day ("2006-01-02") in loc: the key of the pooled daily spend.
func DayOf(t time.Time, loc *time.Location) string { return t.In(loc).Format("2006-01-02") }

// StartOfDay is midnight of t's day in loc (the budget day).
func StartOfDay(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}
