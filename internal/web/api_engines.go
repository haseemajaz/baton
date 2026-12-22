package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"baton/internal/config"
	"baton/internal/connectors"
	"baton/internal/engines"
	"baton/internal/events"
	"baton/internal/routing"
	"baton/internal/settings"
	"baton/internal/state"
)

// EnginesAPI serves the Models view: the engines with their installation,
// credentials and last test, the provider profiles, and the routing table.
// It is registered through Server.Routes, so the server role's middleware
// (Cloudflare Access and the owner's session) and the guard (same origin, JSON
// writes) apply as to every other endpoint. Every change is an audit event.
//
//	GET    /api/engines                -> view
//	PUT    /api/engines/routing        body routing.Table -> view
//	DELETE /api/engines/routing        -> view (defaults again)
//	POST   /api/engines/{id}/enabled   body {"enabled": bool} -> view
//	POST   /api/engines/{id}/test      -> test result (version probe and free key checks)
//	POST   /api/engines/{id}/key-limit body {"usd": n} (0 = none) -> view; id is an engine or profile
type EnginesAPI struct {
	DB  *state.DB
	Cfg config.Config
	// Creds reports which credentials and logins exist (routing.Presence).
	Creds engines.Creds
	// Forget drops Creds' cache after a test; nil = none.
	Forget func()
	// Registry holds the connectors (status, free tests); nil = none shown.
	Registry *connectors.Registry
	// OwnLogin: Claude, Codex and Antigravity may use their own logins here.
	OwnLogin bool
	// Who names the owner for the audit event; required in the server role
	// (nil there refuses writes: fail closed). Elsewhere nil = "local".
	Who func(r *http.Request) (string, bool)
	// Probe finds an engine and asks its version; nil = engines.ProbeEngine.
	Probe func(ctx context.Context, in engines.Info, bin string) engines.Probe
	// Price returns a model's price from Baton's table (nil = unknown); nil
	// = no table.
	Price func(model string) *engines.Price
	// Limits returns an engine's plan-limit readings; nil = none known.
	Limits func(engine string) []engines.Limit
	Now    func() time.Time
	Log    *slog.Logger

	mu     sync.Mutex
	probes map[string]probeAt
}

type probeAt struct {
	p  engines.Probe
	at time.Time
}

// probeTTL is how long a version probe is reused by GET.
const probeTTL = 5 * time.Minute

// Routes registers the endpoints (web.Server.Routes).
func (e *EnginesAPI) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/engines", e.get)
	mux.HandleFunc("PUT /api/engines/routing", e.putRouting)
	mux.HandleFunc("DELETE /api/engines/routing", e.resetRouting)
	mux.HandleFunc("POST /api/engines/{id}/enabled", e.setEnabled)
	mux.HandleFunc("POST /api/engines/{id}/test", e.test)
	mux.HandleFunc("POST /api/engines/{id}/key-limit", e.setKeyLimit)
}

func (e *EnginesAPI) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *EnginesAPI) log() *slog.Logger {
	if e.Log != nil {
		return e.Log
	}
	return slog.Default()
}

type credJSON struct {
	Name       string  `json:"name,omitempty"`
	Connector  string  `json:"connector"`
	Login      bool    `json:"login"`
	Set        bool    `json:"set"`
	Status     string  `json:"status"`
	CheckedAt  *string `json:"checked_at"`
	Detail     string  `json:"detail"`
	SetCommand string  `json:"set_command"`
}

type testJSON struct {
	At     string `json:"at"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

type engineJSON struct {
	engines.Info
	Enabled     bool            `json:"enabled"`
	Probe       engines.Probe   `json:"probe"`
	Ready       bool            `json:"ready"`
	ReadyDetail string          `json:"ready_detail"`
	Credentials []credJSON      `json:"credentials"`
	LastTest    *testJSON       `json:"last_test"`
	Limits      []engines.Limit `json:"limits"`
	spendJSON
}

type profileJSON struct {
	engines.Profile
	Ready       bool   `json:"ready"`
	ReadyDetail string `json:"ready_detail"`
	spendJSON
}

// spendJSON is how a run's spend is bounded: Baton's cost watchdog
// (metered) or a limit the owner set on the key at the provider.
type spendJSON struct {
	Legacy      bool    `json:"legacy"`
	Metered     bool    `json:"metered"`
	KeyLimitUSD float64 `json:"key_limit_usd"`
	SpendOK     bool    `json:"spend_ok"`
	SpendDetail string  `json:"spend_detail"`
}

func (e *EnginesAPI) spend(tab routing.Table, engine, profile, model string) spendJSON {
	t := routing.Target{Engine: engine, Profile: profile, Model: model}
	s := spendJSON{Legacy: engines.Legacy(engine, profile), Metered: engines.Metered(engine, profile)}
	s.KeyLimitUSD, _ = tab.KeyLimitOf(t)
	why := routing.SpendBound(tab, t, e.Price)
	s.SpendOK = why == ""
	switch {
	case s.Legacy:
		s.SpendDetail = "bounded as before engines (Claude's --max-budget-usd, Codex's plan)"
	case s.KeyLimitUSD > 0:
		s.SpendDetail = fmt.Sprintf("key limit set at provider: $%g", s.KeyLimitUSD)
		if s.Metered {
			s.SpendDetail += "; Baton's cost watchdog also stops a run at its cap"
		}
	case s.Metered && engine == engines.OpenCode:
		s.SpendDetail = "Baton's cost watchdog stops a run at its cap; a model without a price in prices.toml needs a key limit"
	case why == "":
		s.SpendDetail = "Baton's cost watchdog stops a run at its cap"
	default:
		s.SpendDetail = why
	}
	if engine == engines.OpenCode && profile == "" && model == "" && s.KeyLimitUSD == 0 {
		s.SpendOK = true // per model: the routing table's models are checked when they run
	}
	return s
}

func (e *EnginesAPI) probe(ctx context.Context, in engines.Info, fresh bool) engines.Probe {
	now := e.now()
	e.mu.Lock()
	if p, ok := e.probes[in.ID]; ok && !fresh && now.Sub(p.at) < probeTTL {
		e.mu.Unlock()
		return p.p
	}
	e.mu.Unlock()
	bin := engines.BinFor(in.ID, e.Cfg.Engines.Bins)
	var p engines.Probe
	if e.Probe != nil {
		p = e.Probe(ctx, in, bin)
	} else {
		p = engines.ProbeEngine(ctx, in, bin, nil, nil)
	}
	e.mu.Lock()
	if e.probes == nil {
		e.probes = map[string]probeAt{}
	}
	e.probes[in.ID] = probeAt{p: p, at: now}
	e.mu.Unlock()
	return p
}

func (e *EnginesAPI) creds() engines.Creds {
	if e.Creds != nil {
		return e.Creds
	}
	return noCreds{}
}

type noCreds struct{}

func (noCreds) Has(string) bool   { return false }
func (noCreds) Login(string) bool { return false }

// ready is whether an engine can run at all, with the first thing missing.
// OpenCode is ready with any one provider key.
func (e *EnginesAPI) ready(in engines.Info, p engines.Probe) (bool, string) {
	if !p.Installed {
		return false, cmpOr(p.Error, in.Bin+" not installed")
	}
	if in.ID == engines.OpenCode {
		why := ""
		for _, m := range []string{"openrouter/x", "deepseek/x", "google/x"} {
			if why = engines.Ready(in.ID, "", m, e.creds(), e.OwnLogin); why == "" {
				return true, ""
			}
		}
		return false, "no provider key (openrouter, deepseek or gemini)"
	}
	why := engines.Ready(in.ID, "", "", e.creds(), e.OwnLogin)
	return why == "", why
}

// ReadyEngines names the engines that are enabled in the routing table and
// can run now (installed, credentials present), for the Setup checklist.
func (e *EnginesAPI) ReadyEngines(ctx context.Context) []string {
	tab, _ := routing.Load(e.DB, e.Cfg)
	var out []string
	for _, in := range engines.All() {
		if !tab.Enabled[in.ID] {
			continue
		}
		if ok, _ := e.ready(in, e.probe(ctx, in, false)); ok {
			out = append(out, in.Name)
		}
	}
	return out
}

func (e *EnginesAPI) credentials(in engines.Info) []credJSON {
	out := []credJSON{}
	if e.Registry == nil {
		return out
	}
	for _, name := range in.Connectors {
		st, err := e.Registry.Get(name)
		if err != nil {
			continue
		}
		c := credJSON{Connector: name, Set: st.SecretSet, Status: st.Status, Detail: st.Detail, SetCommand: st.SetCommand}
		_, c.Login = engines.LoginOf(name)
		c.Login = c.Login || name == "antigravity"
		if st.CheckedAt != nil {
			c.CheckedAt = rfc(*st.CheckedAt)
		}
		out = append(out, c)
	}
	return out
}

func testKey(id string) string { return "engine_test:" + id }

func (e *EnginesAPI) lastTest(id string) *testJSON {
	raw := settings.Get(e.DB, testKey(id), "")
	if raw == "" {
		return nil
	}
	var t testJSON
	if json.Unmarshal([]byte(raw), &t) != nil {
		return nil
	}
	return &t
}

// The view is read by a UI that iterates its lists, so no list or map may be
// encoded as null: a nil slice or map becomes an empty one.

func nonNilInfo(in engines.Info) engines.Info {
	if in.Connectors == nil {
		in.Connectors = []string{}
	}
	if in.Profiles == nil {
		in.Profiles = []string{}
	}
	if in.Models == nil {
		in.Models = []string{}
	}
	if in.Exits == nil {
		in.Exits = map[int]string{}
	}
	return in
}

func nonNilProfile(p engines.Profile) engines.Profile {
	if p.Models == nil {
		p.Models = []string{}
	}
	return p
}

// nonNilTable fills the maps and the fallback lists of t in place.
func nonNilTable(t routing.Table) routing.Table {
	if t.Enabled == nil {
		t.Enabled = map[string]bool{}
	}
	if t.KeyLimits == nil {
		t.KeyLimits = map[string]float64{}
	}
	if t.Routes == nil {
		t.Routes = map[string]map[string]routing.Route{}
	}
	for _, roles := range t.Routes {
		for role, r := range roles {
			if r.Fallbacks == nil {
				r.Fallbacks = []routing.Target{}
				roles[role] = r
			}
		}
	}
	return t
}

// view is GET /api/engines.
func (e *EnginesAPI) view(ctx context.Context) map[string]any {
	tab, src := routing.Load(e.DB, e.Cfg)
	tab = nonNilTable(tab)
	list := make([]engineJSON, 0, len(engines.All()))
	for _, in := range engines.All() {
		j := engineJSON{Info: nonNilInfo(in), Enabled: tab.Enabled[in.ID], Probe: e.probe(ctx, in, false), Credentials: e.credentials(in),
			LastTest: e.lastTest(in.ID), Limits: []engines.Limit{}}
		j.Ready, j.ReadyDetail = e.ready(in, j.Probe)
		j.spendJSON = e.spend(tab, in.ID, "", "")
		if e.Limits != nil {
			if l := e.Limits(in.ID); l != nil {
				j.Limits = l
			}
		}
		list = append(list, j)
	}
	profs := []profileJSON{}
	for _, p := range engines.Profiles() {
		why := engines.Ready(p.Engine, p.ID, "", e.creds(), e.OwnLogin)
		profs = append(profs, profileJSON{Profile: nonNilProfile(p), Ready: why == "", ReadyDetail: why, spendJSON: e.spend(tab, p.Engine, p.ID, "")})
	}
	editable, why := true, ""
	if e.Cfg.Role == config.RoleServer && e.Who == nil {
		editable, why = false, "no browser identity to record changes with"
	}
	notes := []string{
		"The dispatcher runs the implementer route of an item's size (an item tagged #security, #data, #prod, #arch or #design takes the l route; #codex runs on Codex).",
		"Reviewer, reviewer-deep and explorer routes are stored and shown; the dispatcher does not use them yet (Claude runs take subagent models from [models]).",
		"Engine tests are free: a version probe and the key checks that list models or describe the key. Claude and Codex logins are tested from their connectors.",
		"Spend: OpenCode and the Claude Code profiles stream their usage; Baton prices it with prices.toml and stops a run at its cap. Gemini CLI and Antigravity report usage only at the end, so automatic runs need a spend limit set on the key at the provider (Google AI Studio), recorded here as its key limit.",
	}
	if e.Cfg.Role == config.RoleServer {
		notes = append(notes, "On the VM, Antigravity runs only in its Gemini API key mode: its own login lives in the OS keyring, which a run cannot use.",
			"Engine binaries are looked up on Baton's PATH; install them root-owned in /usr/local/bin so baton-agent cannot replace them (deploy/README.md, Engines).")
	}
	return map[string]any{
		"role": cmpOr(e.Cfg.Role, config.RoleLocal), "editable": editable, "readonly_reason": why,
		"engines": list, "profiles": profs, "routing": tab, "routing_source": src, "defaults": nonNilTable(routing.Default(e.Cfg)),
		"sizes": routing.Sizes, "roles": routing.Roles, "max_fallbacks": routing.MaxFallbacks, "notes": notes,
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (e *EnginesAPI) get(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, e.view(r.Context()))
}

// who names the person behind a write; ok false refuses it.
func (e *EnginesAPI) who(r *http.Request) (string, bool) {
	if e.Who != nil {
		return e.Who(r)
	}
	if e.Cfg.Role == config.RoleServer {
		return "", false
	}
	return "local", true
}

var errNotAllowed = errors.New("only the owner's browser session may change engines")

func (e *EnginesAPI) audit(text string) {
	if err := events.Record(e.DB, "settings", "", text); err != nil {
		e.log().Warn("engines: audit event", "err", err)
	}
	e.log().Info("engines: " + text)
}

func (e *EnginesAPI) putRouting(w http.ResponseWriter, r *http.Request) {
	who, ok := e.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotAllowed)
		return
	}
	var t routing.Table
	if err := readJSON(r, &t); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	old, _ := routing.Load(e.DB, e.Cfg)
	if t.Enabled == nil {
		t.Enabled = old.Enabled
	}
	if t.KeyLimits == nil {
		t.KeyLimits = old.KeyLimits
	}
	if err := routing.Save(e.DB, t); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, routing.ErrInvalid) {
			code = http.StatusBadRequest
		}
		writeErr(w, code, err)
		return
	}
	cur, _ := routing.Load(e.DB, e.Cfg)
	e.audit(fmt.Sprintf("engine routing changed by %s: %s", who, cmpOr(routing.Diff(old, cur), "no change")))
	writeJSON(w, e.view(r.Context()))
}

func (e *EnginesAPI) resetRouting(w http.ResponseWriter, r *http.Request) {
	who, ok := e.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotAllowed)
		return
	}
	old, _ := routing.Load(e.DB, e.Cfg)
	if err := routing.Reset(e.DB); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	e.audit(fmt.Sprintf("engine routing reset to defaults by %s: %s", who, cmpOr(routing.Diff(old, routing.Default(e.Cfg)), "no change")))
	writeJSON(w, e.view(r.Context()))
}

func (e *EnginesAPI) setEnabled(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !engines.Known(id) {
		writeErr(w, http.StatusNotFound, errors.New("unknown engine"))
		return
	}
	who, ok := e.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotAllowed)
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := readJSON(r, &body); err != nil || body.Enabled == nil {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"enabled": true|false}`))
		return
	}
	t, _ := routing.Load(e.DB, e.Cfg)
	if t.Enabled[id] == *body.Enabled {
		writeJSON(w, e.view(r.Context()))
		return
	}
	t.Enabled[id] = *body.Enabled
	if err := routing.Save(e.DB, t); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	e.audit(fmt.Sprintf("engine %s %s by %s", id, map[bool]string{true: "enabled", false: "disabled"}[*body.Enabled], who))
	writeJSON(w, e.view(r.Context()))
}

// setKeyLimit records the spend limit the owner set on a key at its provider
// (Baton cannot check it: the providers have no API for it).
func (e *EnginesAPI) setKeyLimit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, prof := engines.GetProfile(id); !prof && (!engines.Known(id) || engines.Legacy(id, "")) {
		writeErr(w, http.StatusNotFound, errors.New("unknown engine or profile (Claude and Codex logins have none)"))
		return
	}
	who, ok := e.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotAllowed)
		return
	}
	var body struct {
		USD *float64 `json:"usd"`
	}
	if err := readJSON(r, &body); err != nil || body.USD == nil {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"usd": number} (0 = none)`))
		return
	}
	t, _ := routing.Load(e.DB, e.Cfg)
	old := t
	t.KeyLimits = map[string]float64{}
	for k, v := range old.KeyLimits {
		t.KeyLimits[k] = v
	}
	if *body.USD == 0 {
		delete(t.KeyLimits, id)
	} else {
		t.KeyLimits[id] = *body.USD
	}
	if err := routing.Save(e.DB, t); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, routing.ErrInvalid) {
			code = http.StatusBadRequest
		}
		writeErr(w, code, err)
		return
	}
	e.audit(fmt.Sprintf("engine key limit changed by %s: %s", who, cmpOr(routing.Diff(old, t), "no change")))
	writeJSON(w, e.view(r.Context()))
}

// freeTest are the connectors an engine test checks: free calls only. The
// claude and codex connector tests make a small model call; they stay on
// the Connectors view.
func freeTest(name string) bool { return name != "claude" && name != "codex" }

func (e *EnginesAPI) test(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	in, ok := engines.Get(id)
	if !ok {
		writeErr(w, http.StatusNotFound, errors.New("unknown engine"))
		return
	}
	if _, ok := e.who(r); !ok {
		writeErr(w, http.StatusForbidden, errNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	p := e.probe(ctx, in, true)
	conns := []credJSON{}
	if e.Registry != nil {
		for _, name := range in.Connectors {
			st, err := e.Registry.Get(name)
			if err != nil || !freeTest(name) || !st.SecretSet {
				continue
			}
			st = e.Registry.Test(ctx, name)
			c := credJSON{Name: name, Connector: name, Set: st.SecretSet, Status: st.Status, Detail: st.Detail, SetCommand: st.SetCommand}
			if st.CheckedAt != nil {
				c.CheckedAt = rfc(*st.CheckedAt)
			}
			conns = append(conns, c)
		}
	}
	if e.Forget != nil {
		e.Forget()
	}
	ready, why := e.ready(in, p)
	res := testJSON{At: rfcOr(e.now()), OK: ready, Detail: why}
	failed := []string{}
	for _, c := range conns {
		if c.Status == connectors.StatusFailing {
			failed = append(failed, c.Connector+": "+c.Detail)
		}
	}
	switch {
	case !p.Installed || p.Error != "":
		res.OK, res.Detail = false, cmpOr(p.Error, "not installed")
	case len(failed) > 0:
		res.OK, res.Detail = false, failed[0]
	case ready:
		res.Detail = "installed (" + cmpOr(p.Version, "version unknown") + "), credentials present"
	}
	if b, err := json.Marshal(res); err == nil {
		_ = settings.Set(e.DB, testKey(id), string(b))
	}
	writeJSON(w, map[string]any{"id": id, "ok": res.OK, "detail": res.Detail, "at": res.At, "probe": p, "connectors": conns})
}
