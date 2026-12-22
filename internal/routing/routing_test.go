package routing

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/engines"
	"baton/internal/settings"
	"baton/internal/state"
)

func newDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestDefaultIsTodaysBehaviour(t *testing.T) {
	cfg := config.Default()
	tab := Default(cfg)
	for id, on := range tab.Enabled {
		if on != (id == engines.Claude || id == engines.Codex) {
			t.Errorf("%s enabled = %v", id, on)
		}
	}
	for _, tc := range []struct{ size, role, model string }{
		{"s", RoleImplementer, cfg.Models.DispatchSmall},
		{"m", RoleImplementer, cfg.Models.DispatchSmall},
		{"l", RoleImplementer, cfg.Models.DispatchLarge},
		{"m", RoleReviewer, cfg.Models.Reviewer},
		{"l", RoleReviewerDeep, cfg.Models.ReviewerDeep},
		{"s", RoleExplorer, cfg.Models.Explorer},
	} {
		c := tab.Chain(tc.size, tc.role)
		if len(c) != 1 || c[0] != (Target{Engine: engines.Claude, Model: tc.model}) {
			t.Errorf("%s/%s = %v", tc.size, tc.role, c)
		}
	}
	if c := tab.Chain("xl", RoleImplementer); len(c) != 1 || c[0].Model != cfg.Models.DispatchSmall {
		t.Errorf("unknown size should count as m: %v", c)
	}
	if err := tab.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidate(t *testing.T) {
	route := func(tg Target, fb ...Target) Table {
		return Table{Routes: map[string]map[string]Route{"m": {RoleImplementer: {Target: tg, Fallbacks: fb}}}}
	}
	cl := Target{Engine: engines.Claude, Model: "claude-sonnet-5-5"}
	tests := []struct {
		name string
		tab  Table
		want string // "" = valid
	}{
		{"claude", route(cl), ""},
		{"deepseek profile", route(Target{Engine: engines.Claude, Profile: engines.ProfileDeepSeek, Model: "deepseek-v4-pro"}), ""},
		{"openrouter id with slash", route(Target{Engine: engines.Claude, Profile: engines.ProfileOpenRouter, Model: "anthropic/claude-sonnet-5"}), ""},
		{"opencode provider/model", route(Target{Engine: engines.OpenCode, Model: "openrouter/anthropic/claude-sonnet-5"}), ""},
		{"fallbacks", route(cl, Target{Engine: engines.Codex}, Target{Engine: engines.Gemini, Model: "gemini-3.8-flash"}), ""},
		{"unknown engine", route(Target{Engine: "gpt"}), "unknown engine"},
		{"profile on codex", route(Target{Engine: engines.Codex, Profile: engines.ProfileDeepSeek}), "does not run on"},
		{"unknown profile", route(Target{Engine: engines.Claude, Profile: "azure"}), "does not run on"},
		{"model with space", route(Target{Engine: engines.Claude, Model: "a b"}), "not a model id"},
		{"model with newline", route(Target{Engine: engines.Claude, Model: "a\nb"}), "not a model id"},
		{"model like a flag", route(Target{Engine: engines.Claude, Model: "--dangerously-skip-permissions"}), "not a model id"},
		{"model too long", route(Target{Engine: engines.Claude, Model: strings.Repeat("x", 121)}), "not a model id"},
		{"opencode without provider", route(Target{Engine: engines.OpenCode, Model: "sonnet"}), "provider/model"},
		{"too many fallbacks", route(cl, cl, cl, cl, cl, cl), "more than 4"},
		{"bad fallback", route(cl, Target{Engine: "x"}), "choice 2"},
		{"unknown size", Table{Routes: map[string]map[string]Route{"xl": {}}}, "unknown size"},
		{"unknown role", Table{Routes: map[string]map[string]Route{"m": {"boss": {Target: cl}}}}, "unknown role"},
		{"unknown enabled engine", Table{Enabled: map[string]bool{"gpt": true}}, "unknown engine"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.tab.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestSaveLoadResetAndFill(t *testing.T) {
	db, cfg := newDB(t), config.Default()
	if _, src := Load(db, cfg); src != SourceDefault {
		t.Fatalf("fresh source = %s", src)
	}
	ds := Target{Engine: engines.Claude, Profile: engines.ProfileDeepSeek, Model: "deepseek-v4-pro"}
	partial := Table{Enabled: map[string]bool{engines.Gemini: true},
		Routes: map[string]map[string]Route{"s": {RoleImplementer: {Target: ds, Fallbacks: []Target{{Engine: engines.Claude, Model: "claude-haiku-5"}}}}}}
	if err := Save(db, partial); err != nil {
		t.Fatal(err)
	}
	got, src := Load(db, cfg)
	if src != SourceStored {
		t.Fatalf("source = %s", src)
	}
	if c := got.Chain("s", RoleImplementer); len(c) != 2 || c[0] != ds || c[1].Model != "claude-haiku-5" {
		t.Errorf("stored chain = %v", c)
	}
	// What the stored table lacks comes from the defaults.
	if c := got.Chain("l", RoleImplementer); len(c) != 1 || c[0].Model != cfg.Models.DispatchLarge {
		t.Errorf("filled chain = %v", c)
	}
	if !got.Enabled[engines.Gemini] || !got.Enabled[engines.Claude] || got.Enabled[engines.OpenCode] {
		t.Errorf("enabled = %v", got.Enabled)
	}
	if d := Diff(Default(cfg), got); !strings.Contains(d, "gemini enabled") || !strings.Contains(d, "s/implementer: claude/"+cfg.Models.DispatchSmall+" -> claude+deepseek/deepseek-v4-pro, claude/claude-haiku-5") {
		t.Errorf("diff = %q", d)
	}
	if d := Diff(got, got); d != "" {
		t.Errorf("self diff = %q", d)
	}
	if err := Save(db, Table{Enabled: map[string]bool{"gpt": true}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid save: %v", err)
	}
	if err := Reset(db); err != nil {
		t.Fatal(err)
	}
	if _, src := Load(db, cfg); src != SourceDefault {
		t.Fatalf("after reset source = %s", src)
	}
	// A corrupt stored table falls back to the defaults.
	if err := settings.Set(db, settingsKey, "{not json"); err != nil {
		t.Fatal(err)
	}
	if _, src := Load(db, cfg); src != SourceDefault {
		t.Fatalf("corrupt source = %s", src)
	}
}

func TestTargetProvider(t *testing.T) {
	for _, tc := range []struct {
		t    Target
		want string
	}{
		{Target{Engine: engines.Claude}, "claude"},
		{Target{Engine: engines.Claude, Profile: engines.ProfileOpenRouter}, "openrouter"},
		{Target{Engine: engines.OpenCode, Model: "deepseek/deepseek-v4-pro"}, "deepseek"},
		{Target{Engine: engines.Gemini}, "gemini"},
	} {
		if got := tc.t.Provider(); got != tc.want {
			t.Errorf("%v: %s", tc.t, got)
		}
	}
}

type fakeCreds struct {
	has    map[string]bool
	logins []string
}

func (f fakeCreds) Has(n string) bool { return f.has[n] }
func (f fakeCreds) Login(n string) bool {
	for _, l := range f.logins {
		if l == n {
			return true
		}
	}
	return false
}

func TestPickerReady(t *testing.T) {
	db, cfg := newDB(t), config.Default()
	tab := Default(cfg)
	tab.Enabled[engines.Gemini] = true
	tab.Enabled[engines.Antigravity] = true
	if err := Save(db, tab); err != nil {
		t.Fatal(err)
	}
	looked := map[string]int{}
	installed := map[string]bool{"gemini": true, "agy": true}
	look := func(bin string) (string, error) {
		looked[bin]++
		if installed[bin] {
			return "/usr/local/bin/" + bin, nil
		}
		return "", errors.New("not found")
	}
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	price := func(m string) *engines.Price {
		if m == "deepseek-v4-pro" {
			return &engines.Price{In: 1, Out: 2}
		}
		return nil
	}
	p := &Picker{DB: db, Cfg: cfg, Creds: fakeCreds{}, LookPath: look, Price: price, Now: func() time.Time { return now }}
	tests := []struct {
		name string
		t    Target
		want string
	}{
		{"claude without token as before engines", Target{Engine: engines.Claude}, ""},
		{"codex without login as before engines", Target{Engine: engines.Codex}, ""},
		{"deepseek profile without key", Target{Engine: engines.Claude, Profile: engines.ProfileDeepSeek}, "no deepseek-api-key"},
		{"opencode disabled", Target{Engine: engines.OpenCode, Model: "openrouter/x"}, "disabled"},
		{"gemini without key or login", Target{Engine: engines.Gemini}, "no gemini-api-key"},
		{"antigravity on the VM needs the key", Target{Engine: engines.Antigravity}, "no gemini-api-key"},
	}
	for _, tt := range tests {
		if got := p.Ready(tt.t); (tt.want == "") != (got == "") || !strings.Contains(got, tt.want) {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
	p.Creds = fakeCreds{has: map[string]bool{"deepseek-api-key": true}, logins: []string{"google-login"}}
	if got := p.Ready(Target{Engine: engines.Claude, Profile: engines.ProfileDeepSeek}); got != "" {
		t.Errorf("deepseek with key: %q", got)
	}
	if got := p.Ready(Target{Engine: engines.Gemini}); !strings.Contains(got, "on the VM") {
		t.Errorf("gemini with a google login on the VM: %q", got)
	}
	if got := p.Ready(Target{Engine: engines.Claude, Profile: engines.ProfileDeepSeek, Model: "deepseek-flash"}); !strings.Contains(got, "no price for deepseek-flash") {
		t.Errorf("deepseek model without a price: %q", got)
	}
	p.OwnLogin = true // Mac: Gemini CLI uses its own Google login
	if got := p.Ready(Target{Engine: engines.Gemini}); !strings.Contains(got, "reports no usage") {
		t.Errorf("gemini without a key limit: %q", got)
	}
	tab.KeyLimits = map[string]float64{engines.Gemini: 20, engines.ProfileDeepSeek: 5}
	if err := Save(db, tab); err != nil {
		t.Fatal(err)
	}
	if got := p.Ready(Target{Engine: engines.Gemini}); got != "" {
		t.Errorf("gemini with google login and a key limit: %q", got)
	}
	if got := p.Ready(Target{Engine: engines.Claude, Profile: engines.ProfileDeepSeek, Model: "deepseek-flash"}); got != "" {
		t.Errorf("deepseek with a key limit: %q", got)
	}
	// Lookups are cached for a minute.
	delete(installed, "gemini")
	if got := p.Ready(Target{Engine: engines.Gemini}); got != "" || looked["gemini"] != 1 {
		t.Errorf("cached lookup: %q, looked %d", got, looked["gemini"])
	}
	now = now.Add(2 * time.Minute)
	if got := p.Ready(Target{Engine: engines.Gemini}); !strings.Contains(got, "not installed") {
		t.Errorf("after the cache: %q", got)
	}
	if c := p.Chain("l", RoleImplementer); len(c) != 1 || c[0].Model != cfg.Models.DispatchLarge {
		t.Errorf("chain = %v", c)
	}
}

func TestPresenceCaches(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	stored, listed := 0, 0
	p := &Presence{
		Stored: func(name string) bool { stored++; return name == "gemini-api-key" },
		Logins: func() []string { listed++; return []string{"codex"} },
		Now:    func() time.Time { return now },
	}
	for range 3 {
		if !p.Has("gemini-api-key") || p.Has("deepseek-api-key") || !p.Login("codex") || p.Login("google-login") {
			t.Fatal("wrong answers")
		}
	}
	if stored != 2 || listed != 1 {
		t.Fatalf("stored %d listed %d", stored, listed)
	}
	now = now.Add(2 * time.Minute)
	p.Has("gemini-api-key")
	p.Login("codex")
	if stored != 3 || listed != 2 {
		t.Fatalf("after TTL: stored %d listed %d", stored, listed)
	}
	p.Forget()
	p.Has("gemini-api-key")
	if stored != 4 {
		t.Fatalf("after Forget: stored %d", stored)
	}
	if (&Presence{}).Has("x") || (&Presence{}).Login("x") {
		t.Fatal("empty presence must report nothing")
	}
}

func TestKeyLimits(t *testing.T) {
	cfg := config.Default()
	a := Default(cfg)
	b := Default(cfg)
	b.KeyLimits = map[string]float64{engines.Gemini: 25, engines.ProfileOpenRouter: 10}
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	if d := Diff(a, b); !strings.Contains(d, "gemini key limit at provider $0 -> $25") || !strings.Contains(d, "openrouter key limit") {
		t.Errorf("diff %q", d)
	}
	if v, ok := b.KeyLimitOf(Target{Engine: engines.Claude, Profile: engines.ProfileOpenRouter}); !ok || v != 10 {
		t.Errorf("profile limit %v %v", v, ok)
	}
	for _, bad := range []map[string]float64{{"nope": 5}, {engines.Gemini: -1}, {engines.Gemini: 2e6}} {
		c := Default(cfg)
		c.KeyLimits = bad
		if err := c.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%v: %v", bad, err)
		}
	}
}
