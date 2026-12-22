package health

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func runDeep(t *testing.T, lim Deep, dd DeepDeps, edit func(*fakeHost)) Result {
	t.Helper()
	f := healthyHost()
	if edit != nil {
		edit(f)
	}
	deps := f.deps()
	deps.Deep = dd
	s := set
	s.Deep = lim
	return Check(context.Background(), s, deps, nil)
}

var allLimits = Deep{Runner: true, DispatcherStale: 10 * time.Minute, TelegramStale: 15 * time.Minute, RunOverdue: 30 * time.Minute, SyncLag: 30 * time.Minute, PushFailures: 3}

func healthyDeep() DeepDeps {
	return DeepDeps{
		RunnerAlive:  func(context.Context) error { return nil },
		DispatchTick: func() (time.Time, bool) { return t0.Add(-time.Minute), true },
		TelegramPoll: func() (string, time.Time, bool) { return "listening", t0.Add(-2 * time.Minute), true },
		OverdueRuns:  func(time.Time, time.Duration) ([]string, error) { return nil, nil },
		ForgejoSync:  func() (time.Time, int, bool) { return t0.Add(-time.Minute), 0, true },
	}
}

func TestDeepChecksHealthy(t *testing.T) {
	r := runDeep(t, allLimits, healthyDeep(), nil)
	if len(r.Problems) != 0 {
		t.Fatalf("problems on a healthy host: %+v", r.Problems)
	}
	for _, k := range []string{KeyRunner, KeyDispatcher, KeyTelegram, KeyOverdue, KeyForgejo} {
		if !slices.Contains(r.Checked, k) {
			t.Errorf("%s not examined, so a recovered alert would never clear", k)
		}
	}
}

func TestDeepChecksProblems(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*DeepDeps)
		want string
	}{
		{"runner down", func(d *DeepDeps) {
			d.RunnerAlive = func(context.Context) error { return errors.New("connection refused") }
		}, KeyRunner},
		{"dispatcher stale", func(d *DeepDeps) {
			d.DispatchTick = func() (time.Time, bool) { return t0.Add(-11 * time.Minute), true }
		}, KeyDispatcher},
		{"telegram silent", func(d *DeepDeps) {
			d.TelegramPoll = func() (string, time.Time, bool) { return "listening", t0.Add(-20 * time.Minute), true }
		}, KeyTelegram},
		{"run overdue", func(d *DeepDeps) {
			d.OverdueRuns = func(time.Time, time.Duration) ([]string, error) { return []string{"r-1", "r-2"}, nil }
		}, KeyOverdue},
		{"runs unreadable", func(d *DeepDeps) {
			d.OverdueRuns = func(time.Time, time.Duration) ([]string, error) { return nil, errors.New("locked") }
		}, KeyOverdue},
		{"push failures", func(d *DeepDeps) {
			d.ForgejoSync = func() (time.Time, int, bool) { return t0.Add(-time.Hour), 3, true }
		}, KeyForgejo},
		{"sync lag", func(d *DeepDeps) {
			d.ForgejoSync = func() (time.Time, int, bool) { return t0.Add(-45 * time.Minute), 1, true }
		}, KeyForgejo},
	} {
		dd := healthyDeep()
		tc.edit(&dd)
		r := runDeep(t, allLimits, dd, nil)
		if got := keys(r.Problems); !slices.Equal(got, []string{tc.want}) {
			t.Errorf("%s: problems %v, want [%s]", tc.name, got, tc.want)
		}
	}
}

func TestDeepChecksStayQuietWhenNothingIsKnown(t *testing.T) {
	// Fresh deploy: no heartbeat yet, Telegram not set up, no sync yet.
	dd := healthyDeep()
	dd.DispatchTick = func() (time.Time, bool) { return time.Time{}, false }
	dd.TelegramPoll = func() (string, time.Time, bool) { return "not running", t0.Add(-100 * time.Hour), true }
	dd.ForgejoSync = func() (time.Time, int, bool) { return time.Time{}, 0, false }
	if r := runDeep(t, allLimits, dd, nil); len(r.Problems) != 0 {
		t.Fatalf("%+v", r.Problems)
	}
}

func TestDeepChecksOffAndNeedBatonUp(t *testing.T) {
	bad := healthyDeep()
	bad.RunnerAlive = func(context.Context) error { return errors.New("x") }
	bad.DispatchTick = func() (time.Time, bool) { return t0.Add(-time.Hour), true }
	// Limits zero: nothing is checked, nothing examined.
	r := runDeep(t, Deep{}, bad, nil)
	if len(r.Problems) != 0 || slices.Contains(r.Checked, KeyRunner) || slices.Contains(r.Checked, KeyDispatcher) {
		t.Fatalf("checks off still ran: %+v %v", r.Problems, r.Checked)
	}
	// Baton's unit is down: its internals are not asked (the unit problem is the news).
	r = runDeep(t, allLimits, bad, func(f *fakeHost) { f.units = map[string]UnitState{"baton.service": {Load: "loaded", Active: "failed"}} })
	if slices.Contains(r.Checked, KeyRunner) || slices.Contains(keys(r.Problems), KeyRunner) {
		t.Fatalf("deep checks ran while baton is down: %+v", r)
	}
	// A zero DeepDeps (old callers) skips every deep check.
	if r := runDeep(t, allLimits, DeepDeps{}, nil); len(r.Problems) != 0 {
		t.Fatalf("%+v", r.Problems)
	}
}
