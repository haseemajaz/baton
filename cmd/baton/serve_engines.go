package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"baton/internal/auth"
	"baton/internal/config"
	"baton/internal/connectors"
	"baton/internal/credentials"
	"baton/internal/dispatch"
	"baton/internal/engines"
	"baton/internal/routing"
	"baton/internal/state"
	"baton/internal/web"
)

// engineWiring is what wireEngines sets up: the routing table's picker,
// each engine's env from its own connector, and the Models API.
type engineWiring struct {
	presence *routing.Presence
	api      *web.EnginesAPI
}

// wireEngines lets the dispatcher route by the engines table. creds may be
// nil (local role before engines): the default store is then opened, and
// read only when an engine other than Claude or Codex needs a key.
func wireEngines(cfg config.Config, db *state.DB, d *dispatch.Dispatcher, creds credentials.Store, reg *connectors.Registry, log *slog.Logger) *engineWiring {
	if creds == nil {
		creds = credentials.Default(cfg)
	}
	ownLogin := cfg.Role != config.RoleServer
	// Logins: the engines' own on the Mac; none on the VM, where runs get
	// keys only (and the Codex login, which the runner handles itself).
	p := &routing.Presence{Stored: creds.Has}
	if ownLogin {
		p.Logins = func() []string { return localLogins(cfg) }
	}
	// The spend check prices with the dispatcher's table, as the watchdog does.
	price := func(model string) *engines.Price { return dispatch.ModelPrice(d.PriceTable(), model) }
	d.Router = &routing.Picker{DB: db, Cfg: cfg, Creds: p, OwnLogin: ownLogin, Price: price}
	d.EngineEnv = func(engine, profile, model string) ([]string, error) {
		needs, err := engines.Needs(engine, profile, model, p.Has, ownLogin)
		if err != nil {
			return nil, err
		}
		return engines.EnvFor(needs, creds.Get)
	}
	// LimitsOK stays nil here: the plan-limit wait (s3/visibility) hooks in
	// through Dispatcher.LimitsOK, asked per engine before a target runs.
	if d.Remote == nil {
		d.Runner = localEngines(cfg)
	}
	if reg == nil {
		reg = &connectors.Registry{DB: db, Creds: creds, Defaults: connectors.DefaultsFromConfig(cfg), Log: log,
			NoAccess: cfg.Role == config.RoleServer && cfg.Server.IdentityMode() == config.IdentityPasskey}
	}
	reg.NoOwnLogins = !ownLogin
	reg.AgyBin = engines.BinFor(engines.Antigravity, cfg.Engines.Bins)
	api := &web.EnginesAPI{DB: db, Cfg: cfg, Creds: p, Forget: p.Forget, Registry: reg, OwnLogin: ownLogin, Price: price, Log: log}
	if cfg.Role == config.RoleServer {
		// Writes name the owner's verified identity; without one they fail.
		api.Who = func(r *http.Request) (string, bool) {
			id, ok := auth.IdentityFrom(r.Context())
			if !ok || id.Email == "" || id.Service {
				return "", false
			}
			return id.Email, true
		}
	}
	return &engineWiring{presence: p, api: api}
}

// agyRunner is how Antigravity runs per the [engines] settings.
func agyRunner(cfg config.Config) engines.AntigravityRunner {
	return engines.AntigravityRunner{NoPTY: !cfg.Engines.AntigravityPTY,
		Idle: time.Duration(cfg.Engines.AntigravityIdleMin) * time.Minute, Hard: time.Duration(cfg.Engines.AntigravityHardMin) * time.Minute}
}

// localEngines runs agents in-process with the [engines] binaries and the
// Antigravity settings.
func localEngines(cfg config.Config) func(tool string) dispatch.Runner {
	bins := cfg.Engines.Bins
	return func(tool string) dispatch.Runner {
		if tool == engines.Antigravity {
			a := agyRunner(cfg)
			a.Bin = engines.BinFor(engines.Antigravity, bins)
			return a
		}
		return engines.For(tool, bins)
	}
}

// localLogins are the logins of this machine's engines: Codex's and Gemini
// CLI's files, and Antigravity's `agy login --status` (cached a minute by
// Presence).
func localLogins(cfg config.Config) []string {
	home := config.Home()
	var out []string
	for _, l := range engines.Logins {
		if fi, err := os.Stat(filepath.Join(home, filepath.FromSlash(l.HomePath))); err == nil && fi.Mode().IsRegular() {
			out = append(out, l.Name)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if engines.AgyLoggedIn(ctx, engines.BinFor(engines.Antigravity, cfg.Engines.Bins), nil) {
		out = append(out, "antigravity")
	}
	return out
}
