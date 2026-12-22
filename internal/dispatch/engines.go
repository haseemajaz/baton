package dispatch

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"baton/internal/engines"
	"baton/internal/routing"
	"baton/internal/state"
	"baton/internal/usage"
)

// Router is the engine seam: which targets may do a size's work and
// whether one can run now. internal/routing.Picker implements it; nil keeps
// Baton's behaviour before engines (the candidate's own tool and model).
type Router interface {
	Chain(size, role string) []routing.Target
	Ready(t routing.Target) string
}

// route picks the target c runs on: the first of its chain that is ready,
// under its plan limit (LimitsOK) and within budget. A fallback is used only
// when the chain lists it; Candidate.Route then says why the ones before it
// were skipped. why is non-empty when no target may start now.
func (d *Dispatcher) route(c Candidate, now time.Time) (Candidate, string) {
	return d.routeAvoiding(c, now, nil)
}

// routeAvoiding is route without the chain's targets that avoid reports
// (nil = none): an automatic retry after a rate limit skips the target that
// was rate limited, so the second attempt goes to the next fallback.
func (d *Dispatcher) routeAvoiding(c Candidate, now time.Time, avoid func(routing.Target) bool) (Candidate, string) {
	if d.Router == nil {
		return c, d.budgetBlocks(c, now)
	}
	chain := d.chain(c)
	if avoid != nil {
		chain = slices.DeleteFunc(slices.Clone(chain), avoid)
	}
	if len(chain) == 0 {
		return c, "no route for size " + c.Size
	}
	var skipped []string
	for i, t := range chain {
		cc := c
		cc.Tool, cc.Profile, cc.Model = t.Engine, t.Profile, t.Model
		why := d.Router.Ready(t)
		if why == "" && d.LimitsOK != nil {
			if ok, w := d.LimitsOK(t.Engine, t.Profile, now); !ok {
				why = cmpOr(w, "plan limit")
			}
		}
		if why == "" {
			why = d.budgetBlocks(cc, now)
		}
		if why == "" {
			if i > 0 {
				cc.Route = fmt.Sprintf("fallback %d: %s", i, strings.Join(skipped, "; "))
			}
			return cc, ""
		}
		skipped = append(skipped, t.String()+": "+why)
	}
	return c, strings.Join(skipped, "; ")
}

// chain is c's targets: Codex alone for a #codex item (as before engines),
// else the implementer route of its size, where an item tagged like large
// work (opusTags) takes the l route.
func (d *Dispatcher) chain(c Candidate) []routing.Target {
	if c.Tool == ToolCodex {
		return []routing.Target{{Engine: engines.Codex}}
	}
	size := c.Size
	if slices.ContainsFunc(c.item.Tags, func(t string) bool { return slices.Contains(opusTags, t) }) {
		size = "l"
	}
	return d.Router.Chain(size, routing.RoleImplementer)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// engineEnv is the env of a run's engine and profile from its connector
// (nil without EngineEnv, as before engines).
func (d *Dispatcher) engineEnv(r live) ([]string, error) {
	if d.EngineEnv == nil {
		return nil, nil
	}
	return d.EngineEnv(r.Tool, r.Profile, r.Model)
}

// newEngine reports an engine whose usage Baton learns only from the run's
// own output (no session logs it ingests).
func newEngine(tool string) bool { return tool != ToolClaude && tool != ToolCodex }

// runUSD is what a finished run is charged: the engine's reported cost (its
// result, else its usage); for a profile run (Claude prices another provider's model by its own table)
// and a new engine without a reported cost, its reported usage priced with
// the price table; else runCost.
func (d *Dispatcher) runUSD(r live, res RunResult) float64 {
	usd := res.USD
	if r.Profile != "" {
		usd = 0 // Claude Code's own figure prices another provider's model by Anthropic's table
	} else if usd <= 0 && res.Usage != nil && res.Usage.CostUSD > 0 {
		usd = res.Usage.CostUSD // the engine's reported cost (OpenCode)
	}
	if usd <= 0 && (r.Profile != "" || newEngine(r.Tool)) && !res.Usage.Empty() {
		if v, ok := usage.Cost(usageRecord(r.Run, res.Usage), d.prices()); ok {
			usd = v
		}
	}
	if usd <= 0 {
		usd = runCost(d.DB, d.prices(), r.Run)
	}
	return usd
}

func usageRecord(r Run, u *engines.Usage) usage.Record {
	return usage.Record{Tool: r.Tool, Session: r.ID, MsgKey: "run:" + r.ID, Model: u.Model, TS: r.Started,
		Input: u.Input, Output: u.Output, CacheWrite5m: u.CacheWrite, CacheRead: u.CacheRead}
}

// recordUsage stores a new engine's reported usage as one usage row of the
// run (session = run id), so the cost report and runCost see it. Claude and
// Codex rows come from their session logs.
func recordUsage(db *state.DB, r Run, u *engines.Usage) {
	if !newEngine(r.Tool) || u.Empty() {
		return
	}
	_, _ = db.Exec(`INSERT OR REPLACE INTO usage (tool, session, msg_key, project_id, model, ts, input, output, cache_write5m, cache_read, reported_usd)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, r.Tool, r.ID, "run:"+r.ID, r.ProjectID, u.Model, r.Started.Unix(), u.Input, u.Output, u.CacheWrite, u.CacheRead, u.CostUSD)
}

// engineName is a run's engine for messages: "claude+deepseek", "gemini".
func engineName(r Run) string {
	if r.Profile != "" {
		return r.Tool + "+" + r.Profile
	}
	return r.Tool
}

func routeNote(route string) string {
	if route == "" {
		return ""
	}
	return "; " + route
}

// watchPrice is the price the cost watchdog of r uses, from Baton's table
// (nil for Claude and Codex on their own logins, bounded as before, and
// for a model without a known price).
func watchPrice(prices usage.Prices, r Run) *engines.Price {
	if engines.Legacy(r.Tool, r.Profile) || prices == nil {
		return nil
	}
	return ModelPrice(prices, engines.PriceModel(r.Tool, r.Profile, r.Model))
}

// ModelPrice is a price-table model's price for the cost watchdog (nil =
// not known). A cache write is priced at the 5-minute rate: agents do not
// ask for the 1-hour cache.
func ModelPrice(prices usage.Prices, model string) *engines.Price {
	p, ok := prices.Lookup(model)
	if model == "" || !ok || !p.Known {
		return nil
	}
	return &engines.Price{In: p.In, Out: p.Out, CacheRead: p.Read, CacheWrite: p.Write5m}
}

// PriceTable is the price table the dispatcher prices runs with.
func (d *Dispatcher) PriceTable() usage.Prices { return d.prices() }
