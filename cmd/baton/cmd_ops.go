package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"baton/internal/alerts"
	"baton/internal/config"
	"baton/internal/connectors"
	"baton/internal/credentials"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/health"
	"baton/internal/notify"
	"baton/internal/retention"
	"baton/internal/runner"
	"baton/internal/satellite"
	"baton/internal/settings"
	"baton/internal/spending"
	"baton/internal/state"
	"baton/internal/telegram"
)

func init() {
	register("alert", "record a problem and notify (systemd OnFailure=) --unit NAME [--message TEXT] [--clear]", cmdAlert)
	register("health", "server role: check units, disk, backup age and /healthz; alert on change [--dry-run]", cmdHealth)
	register("prune", "delete old events and brain events, then compact the database [--days N]", cmdPrune)
}

// unitArg is what a unit name may look like in argv (systemd passes %I, the unescaped instance).
var unitArg = regexp.MustCompile(`^[A-Za-z0-9:_.@-]{1,100}$`)

func alertSender(e *env, log *slog.Logger) notify.Sender {
	var tg notify.Sender
	if e.cfg.Role == config.RoleServer {
		reg := &connectors.Registry{DB: e.db, Creds: credentials.Default(e.cfg), Defaults: connectors.DefaultsFromConfig(e.cfg), Log: log,
			NoAccess: e.cfg.Role == config.RoleServer && e.cfg.Server.IdentityMode() == config.IdentityPasskey}
		tg = reg.Fanout(reg.Notifier(e.cfg.Server.PublicHost), e.cfg.Server.PublicHost, e.cfg.Policy(), workNames(e.db, e.cfg), log)
	}
	return notify.For(e.cfg.Role, tg)
}

// cmdAlert is what baton-alert@.service runs when a unit fails: it records the
// problem (the health strip shows it until `baton health` finds the unit healthy
// again) and sends Telegram when that is set up. A notification that cannot be sent
// is logged, never an error. Nothing secret is in argv: the unit name and a text.
func cmdAlert(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("alert", flag.ContinueOnError)
	unit := fs.String("unit", "", "the failed unit, or any name for a manual alert (required)")
	msg := fs.String("message", "", "text (default: \"<unit> failed\")")
	clear := fs.Bool("clear", false, "clear the alert of --unit instead of raising it")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !unitArg.MatchString(*unit) {
		fmt.Fprintln(os.Stderr, "baton alert: --unit NAME is required (letters, digits and : _ . @ -)")
		return 2
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		return fail(err)
	}
	return alertMain(cfg, *unit, *msg, *clear, alertWiring{
		Sender: func(db *state.DB) notify.Sender { return alertSender(&env{cfg: cfg, db: db}, log) },
		Direct: directSender(cfg, credentials.Default(cfg), nil),
		Log:    log,
	}, out)
}

// alertWiring is what alertMain needs from the host; tests replace it.
type alertWiring struct {
	// Sender is the notifier when the database is open.
	Sender func(db *state.DB) notify.Sender
	// Direct is the notifier when it is not (no database).
	Direct notify.Sender
	Log    *slog.Logger
}

// alertThrottle: a notification of an alert that could not be recorded goes out once an
// hour per alert, however often a timer calls `baton alert`.
const alertThrottle = time.Hour

func alertMain(cfg config.Config, unit, msg string, clear bool, w alertWiring, out io.Writer) int {
	th := &alerts.Throttle{Path: alerts.DefaultThrottlePath(cfg.DataDir), Every: alertThrottle}
	db, derr := state.Open(cfg.StatePath())
	if derr != nil {
		// A broken or full database is when an alert matters most: tell the owner anyway
		// (at most hourly), and exit non-zero because nothing was recorded.
		fmt.Fprintln(os.Stderr, "baton alert: database unavailable:", derr)
		if code := runAlert(alerts.Service{Send: w.Direct, Log: w.Log, Throttle: th}, unit, msg, clear, out); code != 0 {
			return code
		}
		return 1
	}
	defer func() { _ = db.Close() }()
	return runAlert(alerts.Service{DB: db, Send: w.Sender(db), Log: w.Log, Throttle: th}, unit, msg, clear, out)
}

// directSender sends to Telegram when the state database cannot be opened normally.
// The bot token comes from the credential store. The chat ID is the connector's setting
// in the database (the UI stores it there), read through a read-only handle, and
// server.telegram_chat only when that cannot be read (no database, damaged, no chat
// stored). The message is sent once: a send that failed is not retried to another chat,
// it may have arrived. The other channels whose only setting is their address get a line
// too. hc is the HTTP client (nil = default). Only the server role has these.
func directSender(cfg config.Config, creds credentials.Store, hc *http.Client) notify.Sender {
	if cfg.Role != config.RoleServer {
		return notify.For(cfg.Role, nil)
	}
	tg := notify.SenderFunc(func(title, body string) error {
		tok, err := creds.Get("telegram-token")
		if errors.Is(err, credentials.ErrNotFound) {
			return fmt.Errorf("telegram: bot token %w", notify.ErrNotSet)
		}
		if err != nil {
			return errors.New("telegram: the bot token cannot be read")
		}
		chat := storedChat(cfg.StatePath())
		if chat == "" {
			chat = cfg.Server.TelegramChat
		}
		return notify.Telegram{Token: tok, Chat: chat, HTTP: hc, Host: cfg.Server.PublicHost}.Send(title, body)
	})
	// Without a database the work projects' names are unknown, so the other channels say only that
	// there is a message.
	reg := &connectors.Registry{Creds: creds, HTTP: hc}
	return reg.Fanout(tg, cfg.Server.PublicHost, cfg.Policy(), nil, nil)
}

// storedChat returns the chat_id of the telegram connector from the database at path,
// or "" when it cannot be read.
func storedChat(path string) string {
	db, err := openReadOnly(path)
	if err != nil {
		return ""
	}
	defer func() { _ = db.Close() }()
	var raw sql.NullString
	if db.QueryRow(`SELECT config FROM connectors WHERE name = 'telegram'`).Scan(&raw) != nil || !raw.Valid {
		return ""
	}
	var cfg map[string]string
	if json.Unmarshal([]byte(raw.String), &cfg) != nil {
		return ""
	}
	return strings.TrimSpace(cfg["chat_id"])
}

// openReadOnly opens the state database without migrating or writing it, failing fast
// when it is locked.
func openReadOnly(path string) (*state.DB, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(1000)")
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &state.DB{DB: db}, nil
}

func runAlert(svc alerts.Service, unit, msg string, clear bool, out io.Writer) int {
	name := health.UnitKey(unit)
	if clear {
		ok, err := svc.Resolve(name, firstNonEmpty(msg, health.Display(unit)+" is fine"))
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(out, map[bool]string{true: "cleared " + name, false: "no alert " + name}[ok])
		return 0
	}
	if err := svc.Report(name, firstNonEmpty(msg, health.Display(unit)+" failed (journalctl -u "+unit+")")); err != nil {
		return fail(err)
	}
	fmt.Fprintln(out, "recorded", name)
	return 0
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// panicAlertAge is how long the alert of a recovered panic stays in the health strip.
const panicAlertAge = 24 * time.Hour

// macDroppedAlertAge is how long a Mac's "dropped items" notice stays in the health strip.
const macDroppedAlertAge = 7 * 24 * time.Hour

// restartBurst: this many automatic restarts of a unit since the previous run is a crash loop.
const restartBurst = 3

// keyRestarts is the settings key holding the restart counts of the previous run (JSON).
const keyRestarts = "health_restarts"

// healthSettings are the units and limits `baton health` watches on the VM.
func healthSettings(cfg config.Config) health.Settings {
	return health.Settings{
		ActiveUnits:  []string{"baton.service", "baton-runner.socket", "cloudflared.service", "syncthing@baton.service"},
		FailedUnits:  []string{"baton-runner.service", "baton-backup.service", "baton-weekly.service", "baton-health.service", "baton-restore-drill.service"},
		RestartBurst: restartBurst,
		DiskPaths:    []string{"/", "/srv"},
		DiskPercent:  cfg.Health.DiskPercent,
		BackupMaxAge: time.Duration(cfg.Health.BackupMaxAgeHours) * time.Hour,
		DrillMaxAge:  time.Duration(cfg.Health.RestoreDrillMaxAgeDays) * 24 * time.Hour,
		Vault:        cfg.VaultPath,
		Deep: health.Deep{
			Runner:          true,
			DispatcherStale: time.Duration(cfg.Health.DispatcherStaleMin) * time.Minute,
			TelegramStale:   telegramStale,
			RunOverdue:      time.Duration(cfg.Health.RunOverdueMin) * time.Minute,
			SyncLag:         time.Duration(cfg.Health.SyncLagMin) * time.Minute,
			PushFailures:    pushFailures,
		},
	}
}

// Limits of the deep checks that are not settings: the Telegram poller refreshes its state at
// least every 5 minutes while it runs; three Forgejo rounds (a minute apart) in a row failing
// is no blip.
const (
	telegramStale = 15 * time.Minute
	pushFailures  = 3
)

// deepDeps reads Baton's own state for the deep checks: the runner socket, and the
// heartbeats and tables the serve process keeps in the database.
func deepDeps(cfg config.Config, db *state.DB) health.DeepDeps {
	unix := func(key string) (time.Time, bool) {
		n, err := strconv.ParseInt(settings.Get(db, key, ""), 10, 64)
		if err != nil || n <= 0 {
			return time.Time{}, false
		}
		return time.Unix(n, 0), true
	}
	return health.DeepDeps{
		RunnerAlive: func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			_, err := (&runner.Client{Socket: cfg.Server.RunnerSocket}).Alive(ctx)
			return err
		},
		DispatchTick: func() (time.Time, bool) { return unix(settings.KeyDispatchTick) },
		TelegramPoll: func() (string, time.Time, bool) {
			p := telegram.PanelOf(db)
			at, err := time.Parse(time.RFC3339, p.StateAt)
			return p.State, at, err == nil
		},
		OverdueRuns: func(now time.Time, grace time.Duration) ([]string, error) {
			return dispatch.OverdueRuns(db, cfg, now, grace)
		},
		ForgejoSync: func() (time.Time, int, bool) {
			ok, found := unix(settings.KeyForgejoOK)
			fails, _ := strconv.Atoi(settings.Get(db, settings.KeyForgejoFails, "0"))
			return ok, fails, found || fails > 0
		},
	}
}

func cmdHealth(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "print the problems, record and notify nothing")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	if e.cfg.Role != config.RoleServer {
		fmt.Fprintf(os.Stderr, "baton health: server role only (role is %q)\n", e.cfg.Role)
		return 2
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	svc := alerts.Service{DB: e.db, Send: alertSender(e, log), Log: log}
	deps := health.Host(e.cfg.Port, e.cfg.Health.BackupPath(e.cfg.DataDir))
	deps.Deep = deepDeps(e.cfg, e.db)
	return runHealth(context.Background(), e.cfg, svc, deps, *dry, out)
}

func runHealth(ctx context.Context, cfg config.Config, svc alerts.Service, deps health.Deps, dry bool, out io.Writer) int {
	if !dry {
		// A recovered panic stays in the strip for a day, then goes without a message.
		if _, err := alerts.ExpirePrefix(svc.DB, alerts.PanicPrefix, panicAlertAge, time.Now()); err != nil {
			fmt.Fprintln(os.Stderr, "baton health:", err)
		}
		if _, err := alerts.ExpirePrefix(svc.DB, alerts.MacDroppedPrefix, macDroppedAlertAge, time.Now()); err != nil {
			fmt.Fprintln(os.Stderr, "baton health:", err)
		}
	}
	prev := map[string]health.RestartState{}
	_ = json.Unmarshal([]byte(settings.Get(svc.DB, keyRestarts, "{}")), &prev) // none or damaged: no baseline yet
	res := health.Check(ctx, healthSettings(cfg), deps, prev)
	for _, p := range res.Problems {
		fmt.Fprintf(out, "problem %s: %s\n", p.Key, p.Message)
	}
	if len(res.Problems) == 0 {
		fmt.Fprintln(out, "ok")
	}
	if dry {
		return 0
	}
	// Whatever cannot be written must not keep a problem from being reported (a full disk or
	// a locked database is when alerts matter): carry on, and exit non-zero at the end.
	code := 0
	if b, err := json.Marshal(res.Restarts); err == nil {
		if err := settings.Set(svc.DB, keyRestarts, string(b)); err != nil {
			fmt.Fprintln(os.Stderr, "baton health: cannot keep the restart counts:", err)
			code = 1
		}
	}
	active, err := alerts.Active(svc.DB)
	if err != nil {
		// Report the problems anyway; without the current alerts every one counts as new.
		fmt.Fprintln(os.Stderr, "baton health: cannot read the current alerts:", err)
		code = 1
		active = nil
	}
	raised, cleared, err := health.Apply(svc, active, res)
	if err != nil {
		fmt.Fprintln(os.Stderr, "baton health:", err)
		code = 1
	}
	if raised+cleared > 0 {
		fmt.Fprintf(out, "alerts: %d raised, %d cleared\n", raised, cleared)
	}
	return code
}

func cmdPrune(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("prune", flag.ContinueOnError)
	days := fs.Int("days", -1, "keep this many days of events (default [retention] event_days; 0 keeps all)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	if *days < 0 {
		*days = e.cfg.Retention.EventDays
	}
	return runPrune(e, *days, time.Now(), out)
}

func runPrune(e *env, days int, now time.Time, out io.Writer) int {
	pol := retentionPolicy(e, days)
	res, err := retention.Run(e.db, now, pol)
	if err != nil {
		// The steps that worked are done; the weekly unit fails for the rest.
		fmt.Fprintln(os.Stderr, "baton prune:", err)
	}
	var more []string
	if res.RolledUp > 0 {
		more = append(more, fmt.Sprintf("%d usage rows folded into daily rows", res.RolledUp))
	}
	for _, t := range []string{"gate_runs", "sessions", "agent_sessions", "sat_commands", "sat_outbox"} {
		if n := res.Deleted[t]; n > 0 {
			more = append(more, fmt.Sprintf("%d %s", n, t))
		}
	}
	msg := fmt.Sprintf("pruned %d events and %d brain events older than %d days", res.Deleted["events"], res.Deleted["brain_events"], days)
	if days <= 0 {
		msg = "no events deleted (event retention is off)"
		if len(more) == 0 {
			msg = "nothing deleted (retention is off)"
		}
	}
	if len(more) > 0 {
		msg += "; " + strings.Join(more, ", ")
	}
	if err != nil {
		msg += "; with errors: " + oneLine(err.Error())
	}
	if res.Vacuumed {
		msg += "; database compacted"
	}
	fmt.Fprintln(out, msg)
	if err := events.Record(e.db, "retention", "", msg); err != nil {
		return fail(err)
	}
	if err != nil {
		return 1
	}
	return 0
}

// retentionPolicy is what `baton prune` applies: the configured limits, event days as given.
// On a satellite only usage rows already sent to the server are folded.
func retentionPolicy(e *env, eventDays int) retention.Policy {
	r := e.cfg.Retention
	p := retention.Policy{EventDays: eventDays, UsageRollupDays: r.UsageRollupDays, GateRunDays: r.GateRunDays,
		SessionDays: r.SessionDays, OutboxMax: r.OutboxMax, Location: spending.Location(e.db, e.cfg)}
	if e.cfg.Role == config.RoleSatellite {
		p.UsageRowidLimit = -1 // the export has not started: nothing is known to be sent
		if n, ok := satellite.ExportedUsageRowid(e.db); ok && n > 0 {
			p.UsageRowidLimit = n
		}
	}
	return p
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
