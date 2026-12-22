package breaker

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/state"
)

type fixture struct {
	*Service
	now      time.Time
	reported []string
	resolved []string
}

func newFixture(t *testing.T, cfg config.Breaker) *fixture {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f := &fixture{now: time.Unix(1_800_000_000, 0)}
	f.Service = &Service{DB: db, Cfg: cfg, Now: func() time.Time { return f.now }, Rand: func() float64 { return 0.5 },
		Report:  func(name, msg string) { f.reported = append(f.reported, name+": "+msg) },
		Resolve: func(name, msg string) { f.resolved = append(f.resolved, name+": "+msg) }}
	return f
}

func TestProjectStreakSkipsForAnHour(t *testing.T) {
	f := newFixture(t, config.DefaultBreaker())
	for i := 1; i <= 2; i++ {
		if out := f.RecordFailure("p1", "gates failed", KindTask); out.ProjectSkipped {
			t.Fatalf("failure %d skipped the project", i)
		}
	}
	if _, ok := f.ProjectSkip("p1"); ok {
		t.Fatal("two failures must not skip")
	}
	out := f.RecordFailure("p1", "gates failed", KindTask)
	if !out.ProjectSkipped || !out.Until.Equal(f.now.Add(time.Hour)) {
		t.Fatalf("third failure: %+v", out)
	}
	sk, ok := f.ProjectSkip("p1")
	if !ok || sk.Consecutive != 3 || !strings.Contains(sk.Text(), "3 failures in a row") || !strings.Contains(sk.Text(), "gates failed") {
		t.Fatalf("skip = %+v %v", sk, ok)
	}
	if _, ok := f.ProjectSkip("p2"); ok {
		t.Fatal("another project is not skipped")
	}
	if len(f.Skipped()) != 1 {
		t.Fatalf("skipped = %v", f.Skipped())
	}
	// A task failure never counts toward the global breaker.
	if f.Tripped() {
		t.Fatal("task failures tripped the global breaker")
	}
	f.now = f.now.Add(61 * time.Minute)
	if _, ok := f.ProjectSkip("p1"); ok {
		t.Fatal("the skip ends after an hour")
	}
	// The streak is still 3: one more failure skips it again at once.
	if out := f.RecordFailure("p1", "again", KindTask); !out.ProjectSkipped {
		t.Fatalf("the streak continues after the skip: %+v", out)
	}
	f.RecordSuccess("p1")
	if _, ok := f.ProjectSkip("p1"); ok {
		t.Fatal("a success clears the skip")
	}
	if out := f.RecordFailure("p1", "x", KindTask); out.ProjectSkipped {
		t.Fatal("a success resets the streak")
	}
}

func TestGlobalBreakerTripsAndAlertsOnce(t *testing.T) {
	cfg := config.DefaultBreaker()
	f := newFixture(t, cfg)
	f.RecordFailure("a", "rate limit", KindInfra)
	f.now = f.now.Add(time.Minute)
	f.RecordFailure("b", "network", KindInfra)
	if f.Tripped() {
		t.Fatal("two infra failures are below the limit of three")
	}
	f.now = f.now.Add(time.Minute)
	out := f.RecordFailure("c", "api error 529", KindInfra)
	if !out.Tripped || !f.Tripped() {
		t.Fatalf("third infra failure must trip: %+v", out)
	}
	if len(f.reported) != 1 || !strings.Contains(f.reported[0], "3 infrastructure failures") {
		t.Fatalf("one alert on the trip: %v", f.reported)
	}
	// More failures while tripped do not alert again.
	f.RecordFailure("d", "network", KindInfra)
	f.RecordFailure("e", "network", KindInfra)
	if len(f.reported) != 1 {
		t.Fatalf("alerts = %v", f.reported)
	}
	g := f.State()
	if !g.Tripped || g.Backoff != 300 || g.NextProbe <= f.now.Unix() {
		t.Fatalf("state = %+v", g)
	}
}

func TestInfraFailuresOutsideTheWindowDoNotAdd(t *testing.T) {
	f := newFixture(t, config.DefaultBreaker())
	f.RecordFailure("a", "x", KindInfra)
	f.RecordFailure("a", "x", KindInfra)
	f.now = f.now.Add(31 * time.Minute) // the window is 30 min
	f.RecordFailure("b", "x", KindInfra)
	if f.Tripped() {
		t.Fatal("old failures left the window")
	}
}

func TestSuccessAndEngineOKClearTheInfraWindow(t *testing.T) {
	f := newFixture(t, config.DefaultBreaker())
	f.RecordFailure("a", "x", KindInfra)
	f.RecordFailure("b", "x", KindInfra)
	f.EngineOK() // an agent ran to its end: the platform works
	f.RecordFailure("c", "x", KindInfra)
	if f.Tripped() {
		t.Fatal("an engine that worked in between resets the count")
	}
	f.RecordFailure("a", "x", KindInfra)
	f.RecordSuccess("z")
	f.RecordFailure("b", "x", KindInfra)
	if f.Tripped() {
		t.Fatal("a successful run resets the count")
	}
}

func TestProbeBackoffAndAutoReset(t *testing.T) {
	cfg := config.DefaultBreaker()
	f := newFixture(t, cfg)
	for _, p := range []string{"a", "b", "c"} {
		f.RecordFailure(p, "down", KindInfra)
	}
	ctx := context.Background()
	calls := 0
	failing := func(context.Context) error { calls++; return errors.New("still down") }
	if ran, _ := f.Probe(ctx, failing); ran || calls != 0 {
		t.Fatal("the probe waits for its time")
	}
	next := time.Unix(f.State().NextProbe, 0)
	if d := next.Sub(f.now); d != 337*time.Second {
		t.Fatalf("first probe after %v (5 min plus an eighth of jitter, whole seconds)", d)
	}
	f.now = next
	if ran, ok := f.Probe(ctx, failing); !ran || ok || !f.Tripped() {
		t.Fatalf("failed probe: ran=%v ok=%v", ran, ok)
	}
	g := f.State()
	if g.Backoff != 600 || g.Probes != 1 {
		t.Fatalf("backoff doubles: %+v", g)
	}
	// Backoff is capped at probe_max_min.
	for i := 0; i < 8; i++ {
		f.now = time.Unix(f.State().NextProbe, 0)
		f.Probe(ctx, failing)
	}
	if g := f.State(); g.Backoff != 3600 {
		t.Fatalf("backoff capped at an hour: %+v", g)
	}
	f.now = time.Unix(f.State().NextProbe, 0)
	if ran, ok := f.Probe(ctx, func(context.Context) error { return nil }); !ran || !ok || f.Tripped() {
		t.Fatalf("a successful probe resets: ran=%v ok=%v", ran, ok)
	}
	if len(f.resolved) != 1 || !strings.Contains(f.resolved[0], "probe") {
		t.Fatalf("resolve = %v", f.resolved)
	}
	// Tripped again, a nil probe is a success once its time has come.
	for _, p := range []string{"a", "b", "c"} {
		f.RecordFailure(p, "down", KindInfra)
	}
	f.now = time.Unix(f.State().NextProbe, 0)
	if ran, ok := f.Probe(ctx, nil); !ran || !ok {
		t.Fatalf("nil probe: %v %v", ran, ok)
	}
}

func TestManualResetClearsEverything(t *testing.T) {
	f := newFixture(t, config.DefaultBreaker())
	for _, p := range []string{"a", "a", "a"} {
		f.RecordFailure(p, "down", KindInfra)
	}
	if !f.Tripped() {
		t.Fatal("not tripped")
	}
	if _, ok := f.ProjectSkip("a"); !ok {
		t.Fatal("project a is also skipped")
	}
	if !f.Reset("Alex") {
		t.Fatal("reset reports it was tripped")
	}
	if f.Tripped() || len(f.Skipped()) != 0 {
		t.Fatal("reset clears the global breaker and the project skips")
	}
	if f.Reset("Alex") {
		t.Fatal("resetting a healthy breaker reports nothing")
	}
	if len(f.resolved) != 1 || !strings.Contains(f.resolved[0], "Alex") {
		t.Fatalf("resolve = %v", f.resolved)
	}
	// Persisted: a new Service over the same database sees the same state.
	for _, p := range []string{"a", "b", "c"} {
		f.RecordFailure(p, "down", KindInfra)
	}
	g := &Service{DB: f.DB, Now: f.Now}
	if !g.Tripped() {
		t.Fatal("the breaker survives a restart")
	}
}

func TestInfraRetryDelayAndBound(t *testing.T) {
	cfg := config.DefaultBreaker()
	cfg.RetryMax = 2
	f := newFixture(t, cfg)
	lo, hi := 5*time.Minute, 15*time.Minute
	for _, r := range []float64{0, 0.5, 0.999} {
		f.Rand = func() float64 { return r }
		if d := f.RetryDelay(); d < lo || d >= hi {
			t.Errorf("delay %v outside [5m, 15m)", d)
		}
	}
	f.Rand = func() float64 { return 0.5 }
	for i := 1; i <= 2; i++ {
		after, ok, n := f.NoteInfraRetry("p", "T-1", "rate limit")
		if !ok || n != i || !after.Equal(f.now.Add(10*time.Minute)) {
			t.Fatalf("retry %d: %v %v %d", i, after, ok, n)
		}
	}
	w, err := Waiting(f.DB, f.now)
	if err != nil || len(w) != 1 || w["p/T-1"].IsZero() {
		t.Fatalf("waiting = %v %v", w, err)
	}
	f.now = f.now.Add(11 * time.Minute)
	if w, _ := Waiting(f.DB, f.now); len(w) != 0 {
		t.Fatalf("the wait is over: %v", w)
	}
	if _, ok, n := f.NoteInfraRetry("p", "T-1", "rate limit"); ok || n != 3 {
		t.Fatalf("the third requeue is refused: ok=%v n=%d", ok, n)
	}
	f.ClearItem("p", "T-1")
	if _, ok, n := f.NoteInfraRetry("p", "T-1", "x"); !ok || n != 1 {
		t.Fatalf("cleared item starts over: %v %d", ok, n)
	}
}

func TestRestartRequeueOnce(t *testing.T) {
	f := newFixture(t, config.DefaultBreaker())
	if !f.RestartRequeue("p", "T-1") {
		t.Fatal("the first interruption is requeued")
	}
	if f.RestartRequeue("p", "T-1") {
		t.Fatal("the second is not")
	}
	if !f.RestartRequeue("p", "T-2") || !f.RestartRequeue("q", "T-1") {
		t.Fatal("the counter is per item")
	}
	f.ClearItem("p", "T-1")
	if !f.RestartRequeue("p", "T-1") {
		t.Fatal("after a run reached review the item starts over")
	}
}

func TestZeroConfigUsesDefaults(t *testing.T) {
	f := newFixture(t, config.Breaker{})
	for i := 0; i < 3; i++ {
		f.RecordFailure("p", "x", KindTask)
	}
	if _, ok := f.ProjectSkip("p"); !ok {
		t.Fatal("a Service without a config uses the defaults (3 failures)")
	}
}

// T-64: the window counts items, not failures; rows without an item (older ones) count each.
func TestGlobalWindowCountsDistinctItems(t *testing.T) {
	f := newFixture(t, config.DefaultBreaker())
	for range 5 {
		f.RecordItemFailure("a", "T-1", "network", KindInfra)
	}
	if f.Tripped() {
		t.Fatal("one item's repeats tripped the breaker")
	}
	f.RecordItemFailure("b", "T-1", "network", KindInfra) // the same id in another project is another item
	if f.Tripped() {
		t.Fatal("two items tripped the breaker")
	}
	// A row from before the item was stored.
	if _, err := f.DB.Exec(`INSERT INTO breaker_infra (at, project_id, reason) VALUES (?, 'c', 'old')`, f.now.Unix()); err != nil {
		t.Fatal(err)
	}
	if out := f.RecordItemFailure("a", "T-1", "network", KindInfra); !out.Tripped {
		t.Fatal("an old row must still count")
	}
}

// T-64: a probe that works does not forget the grown wait at once; healthy ticks do, a reset by the
// owner does too.
func TestGrownBackoffIsKeptUntilHealthy(t *testing.T) {
	f := newFixture(t, config.DefaultBreaker())
	ctx := context.Background()
	trip := func() {
		t.Helper()
		for _, p := range []string{"a", "b", "c"} {
			f.RecordFailure(p, "down", KindInfra)
		}
		if !f.Tripped() {
			t.Fatal("not tripped")
		}
	}
	probe := func(err error) {
		f.now = time.Unix(f.State().NextProbe, 0)
		f.Probe(ctx, func(context.Context) error { return err })
	}
	trip()
	probe(errors.New("down"))
	probe(errors.New("down")) // 300 -> 600 -> 1200
	probe(nil)
	if f.Tripped() {
		t.Fatal("the probe resets the breaker")
	}
	for range HealthyTicks - 1 {
		f.HealthyTick()
	}
	trip()
	if g := f.State(); g.Backoff != 1200 {
		t.Fatalf("a trip soon after a probe starts from the grown wait: %+v", g)
	}
	probe(nil)
	for range HealthyTicks - 1 {
		f.HealthyTick()
	}
	f.RecordFailure("a", "down", KindInfra) // not healthy: the count starts over
	f.HealthyTick()
	f.EngineOK()
	f.HealthyTick()
	if g := f.State(); g.Backoff != 1200 {
		t.Fatalf("a failure in between restarts the count: %+v", g)
	}
	for range HealthyTicks {
		f.HealthyTick()
	}
	trip()
	if g := f.State(); g.Backoff != 300 {
		t.Fatalf("after enough healthy ticks the wait starts over: %+v", g)
	}
	probe(errors.New("down"))
	probe(nil)
	f.Reset("Alex")
	trip()
	if g := f.State(); g.Backoff != 300 {
		t.Fatalf("the owner's reset forgets the grown wait: %+v", g)
	}
}
