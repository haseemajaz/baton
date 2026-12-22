package dispatch

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/engines"
	"baton/internal/projects"
	"baton/internal/routing"
	"baton/internal/usage"
)

// fakeRouter answers the chain and readiness from maps.
type fakeRouter struct {
	chains map[string][]routing.Target // "size/role"
	why    map[string]string           // target.String() -> reason
	asked  []string
}

func (r *fakeRouter) Chain(size, role string) []routing.Target { return r.chains[size+"/"+role] }
func (r *fakeRouter) Ready(t routing.Target) string {
	r.asked = append(r.asked, t.String())
	return r.why[t.String()]
}

var (
	tDeepSeek = routing.Target{Engine: engines.Claude, Profile: engines.ProfileDeepSeek, Model: "deepseek-v4-pro"}
	tGemini   = routing.Target{Engine: engines.Gemini, Model: "gemini-3.8-flash"}
	tOpenCode = routing.Target{Engine: engines.OpenCode, Model: "openrouter/anthropic/claude-sonnet-5"}
	tOpus     = routing.Target{Engine: engines.Claude, Model: "claude-opus-5-5"}
)

func TestRouteFallbacks(t *testing.T) {
	f := newFixture(t)
	r := &fakeRouter{chains: map[string][]routing.Target{
		"m/implementer": {tDeepSeek, tGemini, tOpenCode},
		"l/implementer": {tOpus},
	}, why: map[string]string{tDeepSeek.String(): "no deepseek-api-key"}}
	d := f.dispatcher(&fakeRunner{}, true)
	d.Router = r
	d.LimitsOK = func(engine, profile string, _ time.Time) (bool, string) {
		if engine == engines.Gemini {
			return false, "gemini at 95% of its daily limit"
		}
		return true, ""
	}
	c, why := d.route(Candidate{Tool: ToolClaude, Size: "m"}, day)
	if why != "" || c.Tool != engines.OpenCode || c.Model != tOpenCode.Model || c.Profile != "" {
		t.Fatalf("picked %+v, why %q", c, why)
	}
	if !strings.HasPrefix(c.Route, "fallback 2: ") || !strings.Contains(c.Route, "no deepseek-api-key") || !strings.Contains(c.Route, "95%") {
		t.Fatalf("route note %q", c.Route)
	}
	// The first ready target runs with no note.
	c, why = d.route(Candidate{Tool: ToolClaude, Size: "l"}, day)
	if why != "" || c.Tool != ToolClaude || c.Model != tOpus.Model || c.Route != "" {
		t.Fatalf("l: %+v %q", c, why)
	}
	// An item tagged like large work takes the l route whatever its size.
	c, _ = d.route(Candidate{Tool: ToolClaude, Size: "s", item: backlog.Item{Tags: []string{"security"}}}, day)
	if c.Model != tOpus.Model {
		t.Fatalf("#security: %+v", c)
	}
	// #codex runs on Codex only, as before engines.
	r.asked = nil
	c, why = d.route(Candidate{Tool: ToolCodex, Size: "m", Model: "gpt-5.5-codex"}, day)
	if why != "" || c.Tool != ToolCodex || !slices.Equal(r.asked, []string{"codex"}) {
		t.Fatalf("codex: %+v %q asked %v", c, why, r.asked)
	}
	// Nothing ready: every reason is reported, nothing is listed that is not in the chain.
	r.why[tOpenCode.String()] = "opencode is disabled"
	c, why = d.route(Candidate{Tool: ToolClaude, Size: "m", Model: "x"}, day)
	if why == "" || strings.Count(why, ";") != 2 || c.Model != "x" {
		t.Fatalf("blocked: %+v %q", c, why)
	}
	// No route for a size.
	if _, why := d.route(Candidate{Tool: ToolClaude, Size: "s"}, day); !strings.Contains(why, "no route") {
		t.Fatalf("no route: %q", why)
	}
}

func TestRouteNilRouterIsBudgetOnly(t *testing.T) {
	f := newFixture(t)
	d := f.dispatcher(&fakeRunner{}, true)
	c := Candidate{Tool: ToolClaude, Size: "m", Model: "claude-sonnet-5-5"}
	got, why := d.route(c, day)
	if why != d.budgetBlocks(c, day) || got.Tool != c.Tool || got.Model != c.Model || got.Route != "" {
		t.Fatalf("%+v %q", got, why)
	}
}

func TestRunOnRoutedEngineRecordsUsage(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:m"))
	run := commitRunner(t)
	inner := run.fn
	run.fn = func(ctx context.Context, s RunSpec) RunResult {
		res := inner(ctx, s)
		res.USD = 0
		res.Usage = &engines.Usage{Model: "anthropic/claude-sonnet-5", Input: 1000, Output: 200, CacheRead: 5000, CostUSD: 0.0421}
		return res
	}
	d := f.dispatcher(run, true)
	var tools []string
	d.Runner = func(tool string) Runner { tools = append(tools, tool); return run }
	d.Router = &fakeRouter{chains: map[string][]routing.Target{"m/implementer": {tDeepSeek, tOpenCode}},
		why: map[string]string{tDeepSeek.String(): "no deepseek-api-key"}}
	var asked []string
	d.EngineEnv = func(engine, profile, model string) ([]string, error) {
		asked = append(asked, engine+"|"+profile+"|"+model)
		return []string{"OPENROUTER_API_KEY=TEST-KEY-not-a-secret"}, nil
	}
	r, err := d.RunNow(context.Background(), p.ID, "T-1")
	if err != nil {
		t.Fatal(err)
	}
	d.Wait()
	got, err := GetRun(f.db, p.ID, "T-1")
	if err != nil || got.State != StateReview {
		t.Fatalf("run %+v %v", got, err)
	}
	if got.Tool != engines.OpenCode || got.Model != tOpenCode.Model || got.Profile != "" || !strings.HasPrefix(got.Route, "fallback 1: ") {
		t.Fatalf("run engine %+v", got)
	}
	if !slices.Equal(tools, []string{engines.OpenCode}) || !slices.Equal(asked, []string{"opencode||" + tOpenCode.Model}) {
		t.Fatalf("runner %v env asked %v", tools, asked)
	}
	spec := run.Specs()[0]
	if spec.Tool != engines.OpenCode || !slices.Equal(spec.EngineEnv, []string{"OPENROUTER_API_KEY=TEST-KEY-not-a-secret"}) {
		t.Fatalf("spec %+v", spec)
	}
	for _, kv := range spec.Env {
		if strings.Contains(kv, "TEST-KEY") {
			t.Fatal("engine secret leaked into the common env")
		}
	}
	// The engine's reported cost is what the run is charged and what the
	// cost report counts.
	if math.Abs(got.USD-0.0421) > 1e-9 {
		t.Fatalf("usd %v", got.USD)
	}
	var reported float64
	var model string
	if err := f.db.QueryRow(`SELECT model, reported_usd FROM usage WHERE tool = ? AND session = ?`, engines.OpenCode, r.ID).Scan(&model, &reported); err != nil {
		t.Fatal(err)
	}
	if model != "anthropic/claude-sonnet-5" || reported != 0.0421 {
		t.Fatalf("usage row %s %v", model, reported)
	}
	usd, rows, err := usage.SessionUSD(f.db, engines.OpenCode, r.ID, usage.SeedPrices())
	if err != nil || rows != 1 || math.Abs(usd-0.0421) > 1e-9 {
		t.Fatalf("SessionUSD %v %d %v", usd, rows, err)
	}
}

func TestProfileRunIgnoresClaudesOwnPrice(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:m"))
	run := commitRunner(t)
	inner := run.fn
	run.fn = func(ctx context.Context, s RunSpec) RunResult {
		res := inner(ctx, s)
		res.USD = 7.5 // Claude Code prices deepseek-v4-pro as if it were Anthropic's
		res.Usage = &engines.Usage{Model: "deepseek-v4-pro", Input: 1_000_000, Output: 1_000_000}
		return res
	}
	d := f.dispatcher(run, true)
	d.Prices = func() (usage.Prices, error) { return usage.SeedPrices(), nil }
	d.Router = &fakeRouter{chains: map[string][]routing.Target{"m/implementer": {tDeepSeek}}}
	d.EngineEnv = func(string, string, string) ([]string, error) {
		return []string{"ANTHROPIC_BASE_URL=https://api.deepseek.com/anthropic", "ANTHROPIC_AUTH_TOKEN=TEST-KEY-not-a-secret"}, nil
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err != nil {
		t.Fatal(err)
	}
	d.Wait()
	got, _ := GetRun(f.db, p.ID, "T-1")
	want := 1.32 + 3.96 // DeepSeek v4-pro peak input + output for 1M each
	if got.Profile != engines.ProfileDeepSeek || math.Abs(got.USD-want) > 1e-6 {
		t.Fatalf("profile run %+v, want usd %v", got, want)
	}
	if s := run.Specs()[0]; s.Profile != engines.ProfileDeepSeek || len(s.EngineEnv) != 2 {
		t.Fatalf("spec %+v", s)
	}
}

func TestEngineEnvErrorFailsTheRun(t *testing.T) {
	f := newFixture(t)
	p := f.repo("alpha", projects.TrackTracked, backlogMD("- [ ] T-1 Do the thing @agent size:m"))
	d := f.dispatcher(&fakeRunner{fn: func(context.Context, RunSpec) RunResult {
		t.Error("the agent ran without its credentials")
		return RunResult{}
	}}, true)
	d.Router = &fakeRouter{chains: map[string][]routing.Target{"m/implementer": {tGemini}}}
	d.EngineEnv = func(string, string, string) ([]string, error) {
		return nil, errors.New("gemini-api-key not set: baton connector set gemini")
	}
	_, err := d.RunNow(context.Background(), p.ID, "T-1")
	d.Wait()
	got, gerr := GetRun(f.db, p.ID, "T-1")
	if err == nil && (gerr != nil || got.State != StateFailed || !strings.Contains(got.Reason, "baton connector set gemini")) {
		t.Fatalf("run %+v %v", got, gerr)
	}
	if err != nil && !strings.Contains(err.Error(), "baton connector set gemini") {
		t.Fatalf("err %v", err)
	}
}

func TestWatchPrice(t *testing.T) {
	prices := usage.Prices{"deepseek-v4-pro": {In: 1.3, Out: 4, Read: 0.1, Write5m: 1.3, Known: true},
		"anthropic/claude-sonnet-5": {In: 3, Out: 15, Known: true}, "mystery": {In: 1}}
	tests := []struct {
		name string
		r    Run
		in   float64 // 0 = nil
	}{
		{"claude own login", Run{Tool: engines.Claude, Model: "deepseek-v4-pro"}, 0},
		{"deepseek profile default model", Run{Tool: engines.Claude, Profile: engines.ProfileDeepSeek}, 1.3},
		{"opencode strips the provider", Run{Tool: engines.OpenCode, Model: "openrouter/anthropic/claude-sonnet-5"}, 3},
		{"unknown price", Run{Tool: engines.OpenCode, Model: "deepseek/mystery"}, 0},
		{"gemini without a table entry", Run{Tool: engines.Gemini, Model: "gemini-x"}, 0},
	}
	for _, tt := range tests {
		got := watchPrice(prices, tt.r)
		if (got == nil) != (tt.in == 0) || got != nil && got.In != tt.in {
			t.Errorf("%s: %+v", tt.name, got)
		}
	}
}
