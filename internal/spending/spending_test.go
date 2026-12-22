package spending

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/settings"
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

func valid() Limits {
	return Limits{DailyUSD: 50, CapUSD: map[string]float64{"s": 3, "m": 8, "l": 15}, CodexRunsPerDay: 6, MonthlyUSD: 600}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name string
		edit func(*Limits)
		want string // "" = valid
	}{
		{"defaults", func(*Limits) {}, ""},
		{"monthly off", func(l *Limits) { l.MonthlyUSD = 0 }, ""},
		{"daily zero stops runs", func(l *Limits) { l.DailyUSD, l.CapUSD = 0, map[string]float64{"s": 0, "m": 0, "l": 0} }, "must be above 0"},
		{"negative daily", func(l *Limits) { l.DailyUSD = -1 }, "daily budget must not be negative"},
		{"daily too high", func(l *Limits) { l.DailyUSD = 5000 }, "at most $1000"},
		{"cap above daily", func(l *Limits) { l.CapUSD["l"] = 60 }, "must not exceed the daily budget"},
		{"cap zero", func(l *Limits) { l.CapUSD["s"] = 0 }, "cap for size s must be above 0"},
		{"cap missing", func(l *Limits) { delete(l.CapUSD, "m") }, "cap for size m is missing"},
		{"unknown size", func(l *Limits) { l.CapUSD["xl"] = 1 }, `unknown size "xl"`},
		{"negative codex", func(l *Limits) { l.CodexRunsPerDay = -1 }, "must not be negative"},
		{"codex too high", func(l *Limits) { l.CodexRunsPerDay = 201 }, "at most 200"},
		{"monthly below daily", func(l *Limits) { l.MonthlyUSD = 20 }, "at least the daily budget"},
		{"monthly negative", func(l *Limits) { l.MonthlyUSD = -5 }, "monthly budget must not be negative"},
		{"monthly too high", func(l *Limits) { l.MonthlyUSD = 30000 }, "at most $20000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := valid()
			tt.edit(&l)
			err := l.Validate()
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("want valid, got %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("want error with %q, got %v", tt.want, err)
			}
		})
	}
}

func TestEffectiveSources(t *testing.T) {
	cfg := config.Default()
	db := openDB(t)
	l, src := Effective(db, cfg)
	if src != SourceConfig || l.DailyUSD != 50 || l.Cap("m") != 8 || l.CodexRunsPerDay != 6 || l.MonthlyUSD != 300 || l.ProjectDailyUSD != 20 {
		t.Fatalf("defaults: %+v from %s", l, src)
	}
	o := valid()
	o.DailyUSD = 40
	if err := SetOverride(db, o); err != nil {
		t.Fatal(err)
	}
	if l, src = Effective(db, cfg); src != SourceOverride || l.DailyUSD != 40 {
		t.Fatalf("override: %+v from %s", l, src)
	}
	bad := valid()
	bad.DailyUSD = -1
	if err := SetOverride(db, bad); err == nil {
		t.Fatal("invalid override stored")
	}
	// A satellite prefers the server's values once it has them.
	cfg.Role = config.RoleSatellite
	if _, src = Effective(db, cfg); src != SourceOverride {
		t.Fatalf("satellite without server values: %s", src)
	}
	srv := valid()
	srv.DailyUSD = 70
	if err := StoreServer(db, srv, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	if l, src = Effective(db, cfg); src != SourceServer || l.DailyUSD != 70 {
		t.Fatalf("satellite: %+v from %s", l, src)
	}
	if err := StoreServer(db, bad, time.Unix(200, 0)); err == nil {
		t.Fatal("invalid server values stored")
	}
	if l, _ = Effective(db, cfg); l.DailyUSD != 70 {
		t.Fatalf("invalid server values replaced valid ones: %+v", l)
	}
	// The server role ignores a stray server row.
	cfg.Role = config.RoleServer
	if l, src = Effective(db, cfg); src != SourceOverride || l.DailyUSD != 40 {
		t.Fatalf("server: %+v from %s", l, src)
	}
	if err := ClearOverride(db); err != nil {
		t.Fatal(err)
	}
	if _, src = Effective(db, cfg); src != SourceConfig {
		t.Fatalf("after clear: %s", src)
	}
	// A corrupt row falls back to the next source.
	if err := settings.Set(db, KeyOverride, "{not json"); err != nil {
		t.Fatal(err)
	}
	if _, src = Effective(db, cfg); src != SourceConfig {
		t.Fatalf("corrupt override: %s", src)
	}
}

func TestDiffAndMinCap(t *testing.T) {
	a, b := valid(), valid()
	if d := Diff(a, b); d != "" {
		t.Fatalf("no change: %q", d)
	}
	b.DailyUSD, b.CapUSD = 40, map[string]float64{"s": 2, "m": 8, "l": 15}
	b.CodexRunsPerDay = 3
	want := "daily $50.00 -> $40.00, cap s $3.00 -> $2.00, codex runs/day 6 -> 3"
	if d := Diff(a, b); d != want {
		t.Fatalf("diff = %q, want %q", d, want)
	}
	if m := b.MinCap(); m != 2 {
		t.Fatalf("min cap = %v", m)
	}
}

// Months are counted in one fixed zone: the configured one (default UTC)
// on the server, the server's on a satellite.
func TestMonthZone(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	cfg := config.Default()
	// Unset: the host's own zone (here TZ), UTC when it cannot be told.
	t.Setenv("TZ", "Europe/Prague")
	if got := Location(db, cfg).String(); got != "Europe/Prague" || ZoneName(cfg) != "Europe/Prague" {
		t.Fatalf("unset zone follows the host: %s / %s", got, ZoneName(cfg))
	}
	// 23:30 UTC on 31 December is already January in Berlin.
	cfg.Dispatch.TimeZone = "Europe/Berlin"
	at := time.Date(2026, 12, 31, 23, 30, 0, 0, time.UTC)
	loc := Location(db, cfg)
	if MonthOf(at, loc) != "2027-01" || !StartOfMonth(at, loc).Equal(time.Date(2026, 12, 31, 23, 0, 0, 0, time.UTC)) {
		t.Fatalf("month %s start %v", MonthOf(at, loc), StartOfMonth(at, loc))
	}
	cfg.Role = config.RoleSatellite
	cfg.Dispatch.TimeZone = "America/New_York"
	if got := Location(db, cfg).String(); got != "America/New_York" {
		t.Fatalf("satellite before sync %s", got)
	}
	if err := StoreServerZone(db, "Europe/Berlin"); err != nil {
		t.Fatal(err)
	}
	if err := StoreServerZone(db, "Mars/Olympus"); err == nil {
		t.Fatal("unknown zone stored")
	}
	if got := Location(db, cfg).String(); got != "Europe/Berlin" {
		t.Fatalf("satellite follows server: %s", got)
	}
	cfg.Role, cfg.Dispatch.TimeZone = config.RoleServer, "Nowhere/Zone"
	if got := Location(db, cfg).String(); got != "Europe/Prague" {
		t.Fatalf("bad name falls back: %s", got)
	}
	if err := config.Validate(config.Config{Dispatch: config.Dispatch{TimeZone: "Nowhere/Zone"}}); err == nil {
		t.Fatal("config accepted an unknown zone")
	}
}

func TestProjectDailyCap(t *testing.T) {
	cfg := config.Default()
	db := openDB(t)
	if err := settings.Set(db, KeyOverride, `{"daily_usd":40,"cap_usd":{"s":3,"m":8,"l":15},"codex_runs_per_day":6,"monthly_usd":200}`); err != nil {
		t.Fatal(err)
	}
	l, src := Effective(db, cfg)
	if src != SourceOverride || l.ProjectDailyUSD != 20 {
		t.Fatalf("an override stored before the per-project cap takes the default: %+v %s", l, src)
	}
	o := valid()
	o.DailyUSD, o.ProjectDailyUSD, o.ProjectUSD = 40, 10, map[string]float64{"p-1": 25, "p-2": 0}
	if err := SetOverride(db, o); err != nil {
		t.Fatal(err)
	}
	l, _ = Effective(db, cfg)
	for id, want := range map[string]float64{"p-1": 25, "p-2": 0, "other": 10} {
		if got := l.ProjectDaily(id); got != want {
			t.Errorf("ProjectDaily(%s) = %v, want %v", id, got, want)
		}
	}
	for name, edit := range map[string]func(*Limits){
		"negative default":   func(l *Limits) { l.ProjectDailyUSD = -1 },
		"default over daily": func(l *Limits) { l.ProjectDailyUSD = l.DailyUSD + 1 },
		"override over max":  func(l *Limits) { l.ProjectUSD = map[string]float64{"p": MaxDailyUSD + 1} },
		"negative override":  func(l *Limits) { l.ProjectUSD = map[string]float64{"p": -1} },
		"blank project name": func(l *Limits) { l.ProjectUSD = map[string]float64{" ": 1} },
	} {
		l := valid()
		edit(&l)
		if l.Validate() == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if d := Diff(valid(), o); !strings.Contains(d, "project p-1 $0.00 -> $25.00") {
		t.Errorf("diff = %q", d)
	}
}

func TestDayInZone(t *testing.T) {
	prague, _ := time.LoadLocation("Europe/Prague")
	at := time.Date(2026, 12, 20, 23, 30, 0, 0, time.UTC) // 00:30 on the 21st in Prague
	if got := DayOf(at, prague); got != "2026-12-21" {
		t.Errorf("DayOf = %s", got)
	}
	if got := StartOfDay(at, prague); !got.Equal(time.Date(2026, 12, 20, 23, 0, 0, 0, time.UTC)) {
		t.Errorf("StartOfDay = %v", got)
	}
}

// An override saved before T-56 holds monthly 0 because that was the default (no cap): it takes the new
// default. One saved after keeps an explicit 0.
func TestOldOverrideTakesTheMonthlyDefault(t *testing.T) {
	cfg := config.Default()
	db := openDB(t)
	if err := settings.Set(db, KeyOverride, `{"daily_usd":40,"cap_usd":{"s":3,"m":8,"l":15},"codex_runs_per_day":6,"monthly_usd":0}`); err != nil {
		t.Fatal(err)
	}
	if l, _ := Effective(db, cfg); l.MonthlyUSD != cfg.Dispatch.MonthlyUSD || l.MonthlyUSD == 0 {
		t.Fatalf("monthly of an old override = %v, want the default %v", l.MonthlyUSD, cfg.Dispatch.MonthlyUSD)
	}
	o := valid()
	o.DailyUSD, o.MonthlyUSD = 40, 0
	if err := SetOverride(db, o); err != nil {
		t.Fatal(err)
	}
	if l, _ := Effective(db, cfg); l.MonthlyUSD != 0 {
		t.Fatalf("an explicit no-monthly-budget was overridden: %v", l.MonthlyUSD)
	}
}
