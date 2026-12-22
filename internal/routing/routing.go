// Package routing decides which engine, provider profile and model does a
// piece of work: per backlog size (s, m, l) and role (implementer, reviewer,
// reviewer-deep, explorer), each with an ordered fallback list, and which
// engines are enabled at all. The defaults are Baton's behaviour before
// engines (Claude with the dispatch_small/large models, Codex by the #codex
// tag); the owner's changes from the Models view are stored in the state
// database and win over them.
package routing

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"baton/internal/config"
	"baton/internal/engines"
	"baton/internal/settings"
	"baton/internal/state"
)

// Roles a route can be set for. The dispatcher runs implementers; the
// other roles are stored and shown, and today Claude runs still take their
// subagent models from [models] (see the design doc, As built).
const (
	RoleImplementer  = "implementer"
	RoleReviewer     = "reviewer"
	RoleReviewerDeep = "reviewer-deep"
	RoleExplorer     = "explorer"
)

// Roles and Sizes in display order.
var (
	Roles = []string{RoleImplementer, RoleReviewer, RoleReviewerDeep, RoleExplorer}
	Sizes = []string{"s", "m", "l"}
)

// MaxFallbacks bounds a route's fallback list.
const MaxFallbacks = 4

// settingsKey holds the owner's table as JSON.
const settingsKey = "engines_routing"

// Target is one engine/profile/model choice.
type Target struct {
	Engine  string `json:"engine"`
	Profile string `json:"profile"`
	Model   string `json:"model"`
}

func (t Target) String() string {
	s := t.Engine
	if t.Profile != "" {
		s += "+" + t.Profile
	}
	if t.Model != "" {
		s += "/" + t.Model
	}
	return s
}

// Provider is who is paid for the target: the profile, else the engine
// (OpenCode: the model's provider).
func (t Target) Provider() string {
	if t.Profile != "" {
		return t.Profile
	}
	if t.Engine == engines.OpenCode {
		p, _, _ := strings.Cut(t.Model, "/")
		return p
	}
	return t.Engine
}

// Route is a primary target and its ordered fallbacks.
type Route struct {
	Target
	Fallbacks []Target `json:"fallbacks"`
}

// Chain is the primary target, then the fallbacks.
func (r Route) Chain() []Target { return append([]Target{r.Target}, r.Fallbacks...) }

// Table is the whole routing.
type Table struct {
	// Enabled lists the engines the dispatcher may use.
	Enabled map[string]bool `json:"enabled"`
	// Routes maps size -> role -> route.
	Routes map[string]map[string]Route `json:"routes"`
	// KeyLimits records the spend limit the owner set on a key at its provider
	// (USD), by engine or profile id. An engine without streamed usage runs
	// only with one; for a metered one it stands in for an unknown price.
	KeyLimits map[string]float64 `json:"key_limits"`
}

// KeyLimitOf returns the recorded provider-side limit of a target's key.
func (t Table) KeyLimitOf(tg Target) (float64, bool) {
	v, ok := t.KeyLimits[cmpOr(tg.Profile, tg.Engine)]
	return v, ok && v > 0
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Default is the table that reproduces Baton's behaviour before engines.
func Default(cfg config.Config) Table {
	m := cfg.Models
	claude := func(model string) Route { return Route{Target: Target{Engine: engines.Claude, Model: model}} }
	t := Table{Enabled: map[string]bool{}, Routes: map[string]map[string]Route{}}
	for _, in := range engines.All() {
		t.Enabled[in.ID] = in.ID == engines.Claude || in.ID == engines.Codex
	}
	for _, size := range Sizes {
		impl := m.DispatchSmall
		if size == "l" {
			impl = m.DispatchLarge
		}
		t.Routes[size] = map[string]Route{
			RoleImplementer: claude(impl), RoleReviewer: claude(m.Reviewer), RoleReviewerDeep: claude(m.ReviewerDeep),
			RoleExplorer: claude(m.Explorer),
		}
	}
	return t
}

// Source says where the table in force comes from.
const (
	SourceDefault = "default"
	SourceStored  = "stored"
)

// Load returns the table in force: The owner's stored table filled up with the
// defaults (a size or role it lacks, an engine it does not mention), or the
// defaults. An unreadable stored table falls back to the defaults.
func Load(db *state.DB, cfg config.Config) (Table, string) {
	def := Default(cfg)
	raw := settings.Get(db, settingsKey, "")
	if raw == "" {
		return def, SourceDefault
	}
	var t Table
	if err := json.Unmarshal([]byte(raw), &t); err != nil || t.Validate() != nil {
		return def, SourceDefault
	}
	return t.fill(def), SourceStored
}

func (t Table) fill(def Table) Table {
	if t.Enabled == nil {
		t.Enabled = map[string]bool{}
	}
	for id, on := range def.Enabled {
		if _, ok := t.Enabled[id]; !ok {
			t.Enabled[id] = on
		}
	}
	if t.Routes == nil {
		t.Routes = map[string]map[string]Route{}
	}
	for size, roles := range def.Routes {
		if t.Routes[size] == nil {
			t.Routes[size] = map[string]Route{}
		}
		for role, r := range roles {
			if _, ok := t.Routes[size][role]; !ok {
				t.Routes[size][role] = r
			}
		}
	}
	return t
}

// ErrInvalid marks a table Save refuses.
var ErrInvalid = errors.New("invalid routing")

// Validate checks engines, profiles, sizes, roles and the fallback lists.
func (t Table) Validate() error {
	for id := range t.Enabled {
		if !engines.Known(id) {
			return fmt.Errorf("%w: unknown engine %q", ErrInvalid, id)
		}
	}
	for id, v := range t.KeyLimits {
		if _, ok := engines.GetProfile(id); !engines.Known(id) && !ok {
			return fmt.Errorf("%w: key limit for unknown engine or profile %q", ErrInvalid, id)
		}
		if v < 0 || v > 1e6 || v != v {
			return fmt.Errorf("%w: key limit of %s must be 0 to 1000000 USD", ErrInvalid, id)
		}
	}
	for size, roles := range t.Routes {
		if !slices.Contains(Sizes, size) {
			return fmt.Errorf("%w: unknown size %q", ErrInvalid, size)
		}
		for role, r := range roles {
			if !slices.Contains(Roles, role) {
				return fmt.Errorf("%w: unknown role %q", ErrInvalid, role)
			}
			if len(r.Fallbacks) > MaxFallbacks {
				return fmt.Errorf("%w: %s/%s has more than %d fallbacks", ErrInvalid, size, role, MaxFallbacks)
			}
			for i, tg := range r.Chain() {
				if err := tg.validate(); err != nil {
					return fmt.Errorf("%w: %s/%s choice %d: %w", ErrInvalid, size, role, i+1, err)
				}
			}
		}
	}
	return nil
}

func (t Target) validate() error {
	if !engines.Known(t.Engine) {
		return fmt.Errorf("unknown engine %q", t.Engine)
	}
	if t.Profile != "" {
		p, ok := engines.GetProfile(t.Profile)
		if !ok || p.Engine != t.Engine {
			return fmt.Errorf("profile %q does not run on %s", t.Profile, t.Engine)
		}
	}
	if !engines.ValidModel(t.Model) {
		return fmt.Errorf("model %q is not a model id (letters, digits and ._:/@+-, not starting with -, at most 120)", t.Model)
	}
	if t.Engine == engines.OpenCode && !strings.Contains(t.Model, "/") {
		return fmt.Errorf("opencode needs a provider/model, got %q", t.Model)
	}
	return nil
}

// Save stores t as the owner's table.
func Save(db *state.DB, t Table) error {
	if err := t.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return settings.Set(db, settingsKey, string(b))
}

// Reset removes the owner's table: the defaults apply again.
func Reset(db *state.DB) error {
	if _, err := db.Exec(`DELETE FROM settings WHERE key = ?`, settingsKey); err != nil {
		return fmt.Errorf("routing reset: %w", err)
	}
	return nil
}

// Chain returns the targets for size and role (an unknown size counts as
// m), first choice first.
func (t Table) Chain(size, role string) []Target {
	roles, ok := t.Routes[size]
	if !ok {
		roles = t.Routes["m"]
	}
	r, ok := roles[role]
	if !ok {
		return nil
	}
	return r.Chain()
}

// Diff describes what changed from a to b for the audit event ("" = no
// change).
func Diff(a, b Table) string {
	var parts []string
	ids := make([]string, 0, len(b.Enabled))
	for id := range b.Enabled {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if a.Enabled[id] != b.Enabled[id] {
			parts = append(parts, fmt.Sprintf("%s %s", id, map[bool]string{true: "enabled", false: "disabled"}[b.Enabled[id]]))
		}
	}
	lids := make([]string, 0, len(a.KeyLimits)+len(b.KeyLimits))
	for id := range a.KeyLimits {
		lids = append(lids, id)
	}
	for id := range b.KeyLimits {
		lids = append(lids, id)
	}
	slices.Sort(lids)
	for _, id := range slices.Compact(lids) {
		if va, vb := a.KeyLimits[id], b.KeyLimits[id]; va != vb {
			parts = append(parts, fmt.Sprintf("%s key limit at provider $%g -> $%g", id, va, vb))
		}
	}
	for _, size := range Sizes {
		for _, role := range Roles {
			ca, cb := chainText(a.Chain(size, role)), chainText(b.Chain(size, role))
			if ca != cb {
				parts = append(parts, fmt.Sprintf("%s/%s: %s -> %s", size, role, ca, cb))
			}
		}
	}
	return strings.Join(parts, "; ")
}

func chainText(ts []Target) string {
	s := make([]string, len(ts))
	for i, t := range ts {
		s[i] = t.String()
	}
	return strings.Join(s, ", ")
}
