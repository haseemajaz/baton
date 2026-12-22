package health

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"baton/internal/alerts"
	"baton/internal/events"
	"baton/internal/state"
)

var t0 = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

type fakeHost struct {
	units    map[string]UnitState
	unitErr  map[string]error
	disk     map[string][2]float64 // percent, fs id
	healthz  error
	backup   time.Time
	backupOK bool
	drill    time.Time
	drillOK  bool
	drillErr error
}

func (f *fakeHost) deps() Deps {
	return Deps{
		Unit: func(_ context.Context, n string) (UnitState, error) {
			if err := f.unitErr[n]; err != nil {
				return UnitState{}, err
			}
			if st, ok := f.units[n]; ok {
				return st, nil
			}
			return UnitState{Load: "loaded", Active: "active"}, nil
		},
		Disk: func(p string) (float64, uint64, error) {
			d, ok := f.disk[p]
			if !ok {
				return 0, 0, errors.New("no such path")
			}
			return d[0], uint64(d[1]), nil
		},
		Healthz:      func(context.Context) error { return f.healthz },
		NewestBackup: func() (time.Time, bool, error) { return f.backup, f.backupOK, nil },
		LastDrill:    func() (time.Time, bool, error) { return f.drill, f.drillOK, f.drillErr },
		Now:          func() time.Time { return t0 },
		Sleep:        func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}
}

var set = Settings{
	ActiveUnits: []string{"baton.service", "baton-runner.socket", "cloudflared.service", "syncthing@baton.service"},
	FailedUnits: []string{"baton-runner.service", "baton-backup.service", "baton-weekly.service"},
	DiskPaths:   []string{"/", "/srv"}, DiskPercent: 85, BackupMaxAge: 36 * time.Hour,
}

func healthyHost() *fakeHost {
	return &fakeHost{disk: map[string][2]float64{"/": {40, 1}, "/srv": {50, 2}}, backup: t0.Add(-5 * time.Hour), backupOK: true}
}

func keys(fs []Finding) []string {
	var k []string
	for _, f := range fs {
		k = append(k, f.Key)
	}
	return k
}

func TestCheck(t *testing.T) {
	tests := []struct {
		name string
		edit func(*fakeHost)
		set  func(*Settings)
		want []string
	}{
		{"all healthy", func(*fakeHost) {}, nil, nil},
		{"baton inactive", func(f *fakeHost) {
			f.units = map[string]UnitState{"baton.service": {Load: "loaded", Active: "inactive"}}
		}, nil, []string{"unit:baton.service"}},
		{"tunnel failed", func(f *fakeHost) {
			f.units = map[string]UnitState{"cloudflared.service": {Load: "loaded", Active: "failed"}}
		}, nil, []string{"unit:cloudflared.service"}},
		{"restart in progress is fine", func(f *fakeHost) {
			f.units = map[string]UnitState{"baton.service": {Load: "loaded", Active: "activating"}}
		}, nil, nil},
		{"crash loop of baton is a problem even though it is only activating", func(f *fakeHost) {
			f.units = map[string]UnitState{"baton.service": {Load: "loaded", Active: "activating", Sub: "auto-restart"}}
		}, nil, []string{"unit:baton.service"}},
		{"queued auto-restart of the tunnel", func(f *fakeHost) {
			f.units = map[string]UnitState{"cloudflared.service": {Load: "loaded", Active: "activating", Sub: "auto-restart-queued"}}
		}, nil, []string{"unit:cloudflared.service"}},
		{"runner crash loop (failed-list unit)", func(f *fakeHost) {
			f.units = map[string]UnitState{"baton-runner.service": {Load: "loaded", Active: "activating", Sub: "auto-restart"}}
		}, nil, []string{"unit:baton-runner.service"}},
		{"a plain start (not a restart) is fine", func(f *fakeHost) {
			f.units = map[string]UnitState{"baton.service": {Load: "loaded", Active: "activating", Sub: "start"}}
		}, nil, nil},
		{"unit not installed is skipped", func(f *fakeHost) {
			f.units = map[string]UnitState{"cloudflared.service": {Load: "not-found", Active: "inactive"}}
		}, nil, nil},
		{"oneshot failed", func(f *fakeHost) {
			f.units = map[string]UnitState{"baton-backup.service": {Load: "loaded", Active: "failed"}}
		}, nil, []string{"unit:baton-backup.service"}},
		{"oneshot idle is fine", func(f *fakeHost) {
			f.units = map[string]UnitState{"baton-weekly.service": {Load: "loaded", Active: "inactive"}}
		}, nil, nil},
		{"systemctl unreadable", func(f *fakeHost) { f.unitErr = map[string]error{"syncthing@baton.service": errors.New("boom")} }, nil, []string{"unit:syncthing@baton.service"}},
		{"disk over threshold", func(f *fakeHost) { f.disk["/srv"] = [2]float64{91, 2} }, nil, []string{"disk:/srv"}},
		{"disk at threshold is fine", func(f *fakeHost) { f.disk["/"] = [2]float64{85, 1} }, nil, nil},
		{"same filesystem reported once", func(f *fakeHost) { f.disk["/"] = [2]float64{95, 7}; f.disk["/srv"] = [2]float64{95, 7} }, nil, []string{"disk:/"}},
		{"disk unreadable", func(f *fakeHost) { delete(f.disk, "/srv") }, nil, []string{"disk:/srv"}},
		{"backup too old", func(f *fakeHost) { f.backup = t0.Add(-37 * time.Hour) }, nil, []string{"backup-age"}},
		{"no backups at all is not a problem", func(f *fakeHost) { f.backupOK = false }, nil, nil},
		{"backup check off", func(f *fakeHost) { f.backup = t0.Add(-999 * time.Hour) }, func(s *Settings) { s.BackupMaxAge = 0 }, nil},
		{"restore drill passed recently", func(f *fakeHost) { f.drill, f.drillOK = t0.Add(-3*24*time.Hour), true }, func(s *Settings) { s.DrillMaxAge = 10 * 24 * time.Hour }, nil},
		{"restore drill stale", func(f *fakeHost) { f.drill, f.drillOK = t0.Add(-11*24*time.Hour), true }, func(s *Settings) { s.DrillMaxAge = 10 * 24 * time.Hour }, []string{"restore-drill-age"}},
		{"no drill stamp: the timer is not installed", func(f *fakeHost) {}, func(s *Settings) { s.DrillMaxAge = 10 * 24 * time.Hour }, nil},
		{"drill stamp unreadable", func(f *fakeHost) { f.drillErr = errors.New("denied") }, func(s *Settings) { s.DrillMaxAge = 10 * 24 * time.Hour }, []string{"restore-drill-age"}},
		{"drill check off", func(f *fakeHost) { f.drill, f.drillOK = t0.Add(-99*24*time.Hour), true }, nil, nil},
		{"healthz fails", func(f *fakeHost) { f.healthz = errors.New("HTTP 503") }, nil, []string{"healthz"}},
		{"healthz not asked while baton is down", func(f *fakeHost) {
			f.healthz = errors.New("no answer")
			f.units = map[string]UnitState{"baton.service": {Load: "loaded", Active: "failed"}}
		}, nil, []string{"unit:baton.service"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := healthyHost()
			tc.edit(f)
			s := set
			if tc.set != nil {
				tc.set(&s)
			}
			got := keys(Check(context.Background(), s, f.deps(), nil).Problems)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("problems = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCheckMessagesHaveNoLinkLookingNames(t *testing.T) {
	f := healthyHost()
	f.units = map[string]UnitState{"baton-runner.socket": {Load: "loaded", Active: "inactive"}, "baton-backup.service": {Load: "loaded", Active: "failed"}}
	probs := Check(context.Background(), set, f.deps(), nil).Problems
	if len(probs) != 2 {
		t.Fatalf("problems = %v", probs)
	}
	for _, p := range probs {
		if strings.Contains(p.Message, ".service") || strings.Contains(p.Message, ".socket") {
			t.Errorf("Telegram would turn this into a link: %q", p.Message)
		}
	}
}

// While baton is down /healthz is not asked, so an open healthz alert must stay open
// (the unit alert covers the outage) instead of being cleared as "recovered".
func TestHealthzNotCheckedWhileBatonDown(t *testing.T) {
	f := healthyHost()
	f.healthz = errors.New("no answer")
	f.units = map[string]UnitState{"baton.service": {Load: "loaded", Active: "failed"}}
	res := Check(context.Background(), set, f.deps(), nil)
	for _, k := range res.Checked {
		if k == KeyHealthz {
			t.Fatalf("healthz listed as checked while baton is down: %v", res.Checked)
		}
	}
	_, clear := Plan([]alerts.Alert{{Name: KeyHealthz, Message: "no answer"}}, res)
	if len(clear) != 0 {
		t.Fatalf("cleared %v without having checked", clear)
	}
	f.units = nil
	f.healthz = nil
	res = Check(context.Background(), set, f.deps(), nil)
	if _, clear := Plan([]alerts.Alert{{Name: KeyHealthz, Message: "no answer"}}, res); len(clear) != 1 {
		t.Fatalf("a real healthy answer must clear it: %v", clear)
	}
}

// Right after a deploy /healthz has no answer yet: it is asked again before it is a problem.
func TestHealthzRetries(t *testing.T) {
	boom := errors.New("connection refused")
	tests := []struct {
		name      string
		answers   []error // per attempt; the last repeats
		cancelAt  int     // cancel ctx during the wait after this many attempts (0 = never)
		wantCalls int
		wantSleep int
		wantProb  bool
	}{
		{"ok at once", []error{nil}, 0, 1, 0, false},
		{"fails once then ok", []error{boom, nil}, 0, 2, 1, false},
		{"fails three times then ok", []error{boom, boom, boom, nil}, 0, 4, 3, false},
		{"fails every time", []error{boom}, 0, 4, 3, true},
		{"ctx done during the retries", []error{boom}, 2, 2, 2, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := healthyHost()
			d := f.deps()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls, sleeps := 0, 0
			d.Healthz = func(context.Context) error {
				i := calls
				calls++
				if i >= len(tc.answers) {
					i = len(tc.answers) - 1
				}
				return tc.answers[i]
			}
			d.Sleep = func(ctx context.Context, dur time.Duration) error {
				sleeps++
				if dur != healthzWait {
					t.Errorf("waited %v, want %v", dur, healthzWait)
				}
				if tc.cancelAt > 0 && calls >= tc.cancelAt {
					cancel()
				}
				return ctx.Err()
			}
			res := Check(ctx, set, d, nil)
			if calls != tc.wantCalls || sleeps != tc.wantSleep {
				t.Errorf("healthz asked %d times, waited %d times; want %d and %d", calls, sleeps, tc.wantCalls, tc.wantSleep)
			}
			checked := false
			for _, k := range res.Checked {
				checked = checked || k == KeyHealthz
			}
			if !checked {
				t.Errorf("healthz not in Checked: %v", res.Checked)
			}
			var got *Finding
			for i, p := range res.Problems {
				if p.Key == KeyHealthz {
					got = &res.Problems[i]
				}
			}
			if (got != nil) != tc.wantProb {
				t.Fatalf("problems %v, want healthz problem: %v", res.Problems, tc.wantProb)
			}
			if got != nil && got.Message != "baton does not answer its local health check (connection refused)" {
				t.Errorf("message %q", got.Message)
			}
			if !tc.wantProb {
				if _, clear := Plan([]alerts.Alert{{Name: KeyHealthz, Message: "no answer"}}, res); len(clear) != 1 {
					t.Errorf("an open healthz alert must clear: %v", clear)
				}
			}
		})
	}
}

func TestSleepCtx(t *testing.T) {
	if err := SleepCtx(context.Background(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if err := SleepCtx(ctx, time.Hour); err == nil || time.Since(start) > time.Second {
		t.Fatalf("a cancelled ctx must end the wait at once, got %v", err)
	}
}

// A unit that crashes every few minutes is "active" whenever it is looked at: only the growth
// of NRestarts between two runs shows it. The problem has its own key and closes only after
// two quiet runs in a row, so a loop that restarts every other run does not flap.
func TestRestartGrowth(t *testing.T) {
	s := set
	s.RestartBurst = 3
	f := healthyHost()
	at := func(unit string, n int) {
		f.units = map[string]UnitState{unit: {Load: "loaded", Active: "active", Restarts: n}}
	}
	const unit, key = "cloudflared.service", "unit:cloudflared.service:restarts"
	run := func(prev map[string]RestartState) Result { return Check(context.Background(), s, f.deps(), prev) }
	has := func(r Result, k string) bool {
		for _, p := range r.Problems {
			if p.Key == k {
				return true
			}
		}
		return false
	}

	at(unit, 10)
	r1 := run(nil)
	if len(r1.Problems) != 0 || r1.Restarts[unit].Count != 10 {
		t.Fatalf("no baseline yet, no problem: %+v", r1)
	}
	at(unit, 12)
	if r := run(r1.Restarts); len(r.Problems) != 0 {
		t.Fatalf("2 restarts are below the burst: %+v", r.Problems)
	}
	at(unit, 13)
	r2 := run(r1.Restarts)
	if len(r2.Problems) != 1 || r2.Problems[0].Key != key {
		t.Fatalf("3 restarts since the last check: %+v", r2.Problems)
	}
	if m := r2.Problems[0].Message; !strings.Contains(m, "restarted 3 times") || strings.Contains(m, ".service") {
		t.Fatalf("message = %q", m)
	}
	// The key is separate from the unit's state key, which stays healthy.
	if has(r2, "unit:"+unit) {
		t.Fatal("growth must not use the unit's own key")
	}
	// One quiet run: still open (no flapping). Two: closed, and Plan clears the alert.
	r3 := run(r2.Restarts)
	if !has(r3, key) {
		t.Fatalf("one quiet run must not close it: %+v", r3.Problems)
	}
	// Growth in between starts the count again.
	at(unit, 17)
	r4 := run(r3.Restarts)
	if !has(r4, key) || r4.Restarts[unit].Quiet != 0 {
		t.Fatalf("growth resets the quiet count: %+v %+v", r4.Problems, r4.Restarts)
	}
	r5 := run(r4.Restarts)
	r6 := run(r5.Restarts)
	if len(r6.Problems) != 0 {
		t.Fatalf("two quiet runs close it: %+v", r6.Problems)
	}
	if _, clear := Plan([]alerts.Alert{{Name: key}}, r6); len(clear) != 1 {
		t.Fatalf("the alert must clear: %v", clear)
	}
	if _, clear := Plan([]alerts.Alert{{Name: key}}, r3); len(clear) != 0 {
		t.Fatal("an open crash loop is not cleared")
	}
	// A manual start resets the counter: that is no growth.
	at(unit, 0)
	if r := run(r6.Restarts); len(r.Problems) != 0 {
		t.Fatalf("reset counter: %+v", r.Problems)
	}
	// A failed-list unit is read too; auto-restart and growth are two problems with two keys.
	f.units = map[string]UnitState{"baton-runner.service": {Load: "loaded", Active: "active", Restarts: 20}}
	if r := run(map[string]RestartState{"baton-runner.service": {Count: 10}}); !has(r, "unit:baton-runner.service:restarts") {
		t.Fatalf("runner crash loop: %+v", r.Problems)
	}
	f.units = map[string]UnitState{"baton.service": {Load: "loaded", Active: "activating", Sub: "auto-restart", Restarts: 20}}
	if r := run(map[string]RestartState{"baton.service": {Count: 10}}); len(r.Problems) != 2 {
		t.Fatalf("auto-restart and growth: %+v", r.Problems)
	}
	// systemd without NRestarts, or the check off: nothing to compare, nothing examined.
	f.units = map[string]UnitState{"baton.service": {Load: "loaded", Active: "active", Restarts: -1}}
	r := run(map[string]RestartState{"baton.service": {Count: 10}})
	for _, k := range r.Checked {
		if k == "unit:baton.service:restarts" {
			t.Fatalf("unknown count examined: %v", r.Checked)
		}
	}
	// An unreadable count keeps an open alert and its state; the next readable run goes on.
	open := map[string]RestartState{unit: {Count: 30, Alerting: true}}
	f.units = map[string]UnitState{unit: {Load: "loaded", Active: "active", Restarts: -1}}
	rUnknown := run(open)
	if rUnknown.Restarts[unit] != open[unit] {
		t.Fatalf("state lost on an unreadable count: %+v", rUnknown.Restarts)
	}
	if _, clear := Plan([]alerts.Alert{{Name: key}}, rUnknown); len(clear) != 0 {
		t.Fatal("an unreadable count must not clear an open crash loop")
	}
	f.unitErr = map[string]error{unit: errors.New("dbus timeout")}
	rErr := run(open)
	if rErr.Restarts[unit] != open[unit] {
		t.Fatalf("state lost on a read error: %+v", rErr.Restarts)
	}
	if _, clear := Plan([]alerts.Alert{{Name: key}}, rErr); len(clear) != 0 {
		t.Fatal("a read error must not clear an open crash loop")
	}
	f.unitErr = nil
	at(unit, 30)
	rq1 := run(rErr.Restarts)
	rq2 := run(rq1.Restarts)
	if !has(rq1, key) || has(rq2, key) {
		t.Fatalf("after the error, two quiet runs close it: %+v / %+v", rq1.Problems, rq2.Problems)
	}
	// A unit that is gone, or the check switched off: examined, so an open alert clears.
	f.units = map[string]UnitState{unit: {Load: "not-found"}}
	if _, clear := Plan([]alerts.Alert{{Name: key}}, run(open)); len(clear) != 1 {
		t.Fatal("a removed unit's crash-loop alert must clear")
	}
	s.RestartBurst = 0
	f.units = map[string]UnitState{"baton.service": {Load: "loaded", Active: "active", Restarts: 99}}
	if r := run(map[string]RestartState{"baton.service": {Count: 1}}); len(r.Problems) != 0 {
		t.Fatalf("burst 0 is off: %+v", r.Problems)
	}
	f.units = map[string]UnitState{unit: {Load: "loaded", Active: "active", Restarts: 99}}
	if _, clear := Plan([]alerts.Alert{{Name: key}}, run(open)); len(clear) != 1 {
		t.Fatal("with the check off an open crash-loop alert must clear")
	}
}

func TestPlan(t *testing.T) {
	al := func(names ...string) []alerts.Alert {
		var out []alerts.Alert
		for _, n := range names {
			out = append(out, alerts.Alert{Name: n, Message: n + " broke", Since: t0})
		}
		return out
	}
	res := func(problems ...string) Result {
		r := Result{Checked: []string{"unit:baton.service", "disk:/", "healthz"}}
		for _, p := range problems {
			r.Problems = append(r.Problems, Finding{p, p + " is bad"})
		}
		return r
	}
	tests := []struct {
		name   string
		active []alerts.Alert
		res    Result
		raise  []string
		clear  []string
	}{
		{"nothing wrong, nothing current", nil, res(), nil, nil},
		{"a problem appears: raised once", nil, res("disk:/"), []string{"disk:/"}, nil},
		{"still there: silent", al("disk:/"), res("disk:/"), nil, nil},
		{"gone: cleared", al("disk:/"), res(), nil, []string{"disk:/"}},
		{"one clears while another appears", al("disk:/"), res("healthz"), []string{"healthz"}, []string{"disk:/"}},
		{"alert of a key this run did not check stays", al("unit:test"), res(), nil, nil},
		{"OnFailure alert of a checked unit clears when healthy", al("unit:baton.service"), res(), nil, []string{"unit:baton.service"}},
		{"two problems at once, sorted", nil, res("healthz", "disk:/"), []string{"disk:/", "healthz"}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raise, clear := Plan(tc.active, tc.res)
			var cl []string
			for _, a := range clear {
				cl = append(cl, a.Name)
			}
			if !reflect.DeepEqual(keys(raise), tc.raise) || !reflect.DeepEqual(cl, tc.clear) {
				t.Fatalf("raise %v clear %v, want %v and %v", keys(raise), cl, tc.raise, tc.clear)
			}
		})
	}
}

type senderFunc func(title, body string)

func (f senderFunc) Send(title, body string) error { f(title, body); return nil }

// The timer runs again and again: only the transitions are recorded.
func TestApplyAcrossRuns(t *testing.T) {
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var sent []string
	svc := alerts.Service{DB: db, Send: senderFunc(func(title, body string) { sent = append(sent, title+": "+body) })}
	f := healthyHost()
	run := func() (int, int) {
		active, err := alerts.Active(db)
		if err != nil {
			t.Fatal(err)
		}
		raised, cleared, err := Apply(svc, active, Check(context.Background(), set, f.deps(), nil))
		if err != nil {
			t.Fatal(err)
		}
		return raised, cleared
	}
	if r, c := run(); r != 0 || c != 0 || len(sent) != 0 {
		t.Fatalf("healthy host: %d %d %v", r, c, sent)
	}
	f.units = map[string]UnitState{"cloudflared.service": {Load: "loaded", Active: "inactive"}}
	for i := range 3 {
		r, c := run()
		wantRaised := 0
		if i == 0 {
			wantRaised = 1
		}
		if r != wantRaised || c != 0 {
			t.Fatalf("run %d while down: raised %d cleared %d", i, r, c)
		}
	}
	if len(sent) != 1 || !strings.HasPrefix(sent[0], "Baton problem") {
		t.Fatalf("one message for three bad runs: %v", sent)
	}
	if act, _ := alerts.Active(db); len(act) != 1 {
		t.Fatalf("the problem must stay current: %v", act)
	}
	f.units = nil
	if r, c := run(); r != 0 || c != 1 {
		t.Fatalf("recovery: %d %d", r, c)
	}
	if r, c := run(); r != 0 || c != 0 || len(sent) != 2 || !strings.HasPrefix(sent[1], "Baton recovered") {
		t.Fatalf("after recovery: %d %d %v", r, c, sent)
	}
	if act, _ := alerts.Active(db); len(act) != 0 {
		t.Fatalf("still current: %v", act)
	}
	evs, _ := events.List(db, time.Time{}, 0)
	if len(evs) != 2 {
		t.Fatalf("events = %+v", evs)
	}
}

func TestParseUnitState(t *testing.T) {
	st, err := parseUnitState("LoadState=loaded\nActiveState=active\nSubState=running\nNRestarts=7\n")
	if err != nil || st != (UnitState{Load: "loaded", Active: "active", Sub: "running", Restarts: 7}) {
		t.Fatalf("%+v %v", st, err)
	}
	if st, err := parseUnitState("LoadState=loaded\nActiveState=active\n"); err != nil || st.Restarts != -1 {
		t.Fatalf("an old systemd without NRestarts: %+v %v", st, err)
	}
	if _, err := parseUnitState(""); err == nil {
		t.Fatal("empty output must be an error")
	}
}

func TestNewestBackup(t *testing.T) {
	dir := t.TempDir()
	if _, found, err := newestBackup(filepath.Join(dir, "missing")); found || err != nil {
		t.Fatalf("missing dir: %v %v", found, err)
	}
	if _, found, _ := newestBackup(""); found {
		t.Fatal("no dir configured")
	}
	for _, n := range []string{"baton-20261217-031500.age", "baton-20261218-031500.age", ".baton-20261219-031500.age.partial", "notes.txt", "baton-bad.age"} {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, found, err := newestBackup(dir)
	if err != nil || !found || !got.Equal(time.Date(2026, 12, 18, 3, 15, 0, 0, time.UTC)) {
		t.Fatalf("newest = %v %v %v", got, found, err)
	}
	if _, found, _ := newestBackup(t.TempDir()); found {
		t.Fatal("a dir without backups is not a backup setup")
	}
}

func TestLastDrill(t *testing.T) {
	dir := t.TempDir()
	if _, found, err := lastDrill(dir); found || err != nil {
		t.Fatalf("no stamp: %v %v", found, err)
	}
	if _, found, _ := lastDrill(""); found {
		t.Fatal("no dir configured")
	}
	if err := os.WriteFile(filepath.Join(dir, DrillStamp), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 14, 21, 30, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(dir, DrillStamp), at, at); err != nil {
		t.Fatal(err)
	}
	if got, found, err := lastDrill(dir); err != nil || !found || !got.Equal(at) {
		t.Fatalf("stamp = %v %v %v", got, found, err)
	}
}

func TestLocalHealthz(t *testing.T) {
	code := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.WriteHeader(code)
	}))
	defer srv.Close()
	port, _ := strconv.Atoi(srv.URL[strings.LastIndex(srv.URL, ":")+1:])
	if err := localHealthz(context.Background(), srv.Client(), port); err != nil {
		t.Fatal(err)
	}
	code = http.StatusServiceUnavailable
	if err := localHealthz(context.Background(), srv.Client(), port); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("err = %v", err)
	}
	srv.Close()
	if err := localHealthz(context.Background(), http.DefaultClient, port); err == nil {
		t.Fatal("a closed port must fail")
	}
}

func TestDiskUsageOfTempDir(t *testing.T) {
	pct, id, err := diskUsage(t.TempDir())
	if err != nil || pct < 0 || pct > 100 || id == 0 {
		t.Fatalf("usage = %v %v %v", pct, id, err)
	}
}

func TestDisplay(t *testing.T) {
	for in, want := range map[string]string{"baton.service": "baton", "baton-runner.socket": "baton-runner socket", "syncthing@baton.service": "syncthing@baton", "weird": "weird"} {
		if got := Display(in); got != want {
			t.Errorf("Display(%q) = %q, want %q", in, got, want)
		}
	}
}

// A missing brain vault folder is an alert (the server role names a vault); it clears when the
// folder is back, and is not asked when no vault is configured.
func TestCheckBrainVault(t *testing.T) {
	f := healthyHost()
	d := f.deps()
	missing := true
	d.Stat = func(string) error {
		if missing {
			return &os.PathError{Op: "stat", Path: "/v", Err: os.ErrNotExist}
		}
		return nil
	}
	s := set
	s.Vault = "/v"
	r := Check(context.Background(), s, d, nil)
	if got := keys(r.Problems); !reflect.DeepEqual(got, []string{KeyVault}) {
		t.Fatalf("problems = %v", got)
	}
	if strings.Contains(r.Problems[0].Message, ".") && strings.Contains(r.Problems[0].Message, "toml") {
		t.Errorf("link-looking name in %q", r.Problems[0].Message)
	}
	// Raised once, then current: no repeat; cleared on recovery.
	active := []alerts.Alert{{Name: KeyVault}}
	if raise, clear := Plan(active, r); len(raise) != 0 || len(clear) != 0 {
		t.Errorf("an open vault alert was raised again or cleared: %v %v", raise, clear)
	}
	missing = false
	r = Check(context.Background(), s, d, nil)
	if len(r.Problems) != 0 {
		t.Fatalf("problems after the folder is back: %v", r.Problems)
	}
	if _, clear := Plan(active, r); len(clear) != 1 {
		t.Errorf("the alert was not cleared")
	}
	// Other errors (permission) are not "missing"; no vault configured: not asked.
	d.Stat = func(string) error { return os.ErrPermission }
	if r := Check(context.Background(), s, d, nil); len(r.Problems) != 0 {
		t.Errorf("a permission error is not a missing vault: %v", r.Problems)
	}
	missing = true
	d.Stat = func(string) error { return os.ErrNotExist }
	if r := Check(context.Background(), set, d, nil); len(r.Problems) != 0 {
		t.Errorf("asked without a configured vault: %v", r.Problems)
	}
}
