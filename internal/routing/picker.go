package routing

import (
	"os/exec"
	"sync"
	"time"

	"baton/internal/config"
	"baton/internal/engines"
	"baton/internal/state"
)

// Picker answers the dispatcher's routing questions: the chain of targets
// for a size and role, and whether a target can run now (enabled,
// installed, credentials present). It never reads a secret's value.
type Picker struct {
	DB  *state.DB
	Cfg config.Config
	// Creds reports which credentials and logins exist.
	Creds engines.Creds
	// OwnLogin is true where Claude, Codex and Antigravity may use their
	// own logins (local and satellite roles).
	OwnLogin bool
	// LookPath finds a binary; nil = exec.LookPath. Results are cached for
	// a minute.
	LookPath func(string) (string, error)
	// Price returns a model's price from Baton's table (nil = unknown).
	Price func(model string) *engines.Price
	Now   func() time.Time

	mu    sync.Mutex
	found map[string]foundAt
}

type foundAt struct {
	ok bool
	at time.Time
}

// Chain is the table's chain for size and role.
func (p *Picker) Chain(size, role string) []Target {
	t, _ := Load(p.DB, p.Cfg)
	return t.Chain(size, role)
}

// Ready returns "" when t may run now, else why not.
func (p *Picker) Ready(t Target) string {
	tab, _ := Load(p.DB, p.Cfg)
	if !tab.Enabled[t.Engine] {
		return t.Engine + " is disabled"
	}
	// Claude and Codex binaries are found when the run starts, as before
	// engines (on the VM the runner finds them, not Baton). Without a
	// profile their login is checked then too, and a miss fails the run
	// with its reason.
	legacy := t.Engine == engines.Claude || t.Engine == engines.Codex
	if legacy && t.Profile == "" {
		return ""
	}
	if !legacy && !p.installed(t.Engine) {
		return engines.BinFor(t.Engine, p.Cfg.Engines.Bins) + " not installed"
	}
	if p.Creds == nil {
		return "no credential store"
	}
	if why := engines.Ready(t.Engine, t.Profile, t.Model, p.Creds, p.OwnLogin); why != "" {
		return why
	}
	return SpendBound(tab, t, p.Price)
}

// SpendBound says why a run of t would have no bound on its spend ("" =
// bounded): an engine without streamed usage needs a key limit recorded; a
// metered one a price in Baton's table (or a key limit). price nil = no
// table.
func SpendBound(tab Table, t Target, price func(string) *engines.Price) string {
	if engines.Legacy(t.Engine, t.Profile) {
		return ""
	}
	if _, ok := tab.KeyLimitOf(t); ok {
		return ""
	}
	who := cmpOr(t.Profile, t.Engine)
	if !engines.Metered(t.Engine, t.Profile) {
		return who + " reports no usage while it runs: set a spend limit on its key at the provider and record it in Models"
	}
	model := engines.PriceModel(t.Engine, t.Profile, t.Model)
	if price == nil || model == "" || price(model) == nil {
		return "no price for " + cmpOr(t.Model, "its default model") + " in prices.toml: the spend cap cannot be enforced (add the price, or record the key's limit at the provider in Models)"
	}
	return ""
}

func (p *Picker) installed(engine string) bool {
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if f, ok := p.found[engine]; ok && now.Sub(f.at) < time.Minute {
		return f.ok
	}
	look := p.LookPath
	if look == nil {
		look = exec.LookPath
	}
	_, err := look(engines.BinFor(engine, p.Cfg.Engines.Bins))
	if p.found == nil {
		p.found = map[string]foundAt{}
	}
	p.found[engine] = foundAt{ok: err == nil, at: now}
	return err == nil
}
