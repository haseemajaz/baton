package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/satellite"
	"baton/internal/settings"
	"baton/internal/state"
	"baton/internal/usage"
)

func init() {
	register("satellite", "satellites: `pair <name>`, `devices`, `revoke <id>` (server); `access` (Access service token on stdin), `join --server URL --code CODE` or `join` (token on stdin), `backfill [--dry-run] [--since YYYY-MM-DD]` (new machine / Mac)", cmdSatellite)
}

// credentialStore opens the role's credential store (files on the VM, the
// Keychain on the Mac). Tests replace it.
var credentialStore = func(cfg config.Config) (credentials.Store, error) { return credentials.Default(cfg), nil }

// satelliteStdin is where `baton satellite join` reads the device token.
var satelliteStdin io.Reader = os.Stdin

func cmdSatellite(args []string, out io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: baton satellite pair <name> | devices [--json] | revoke <id> | access | join [--server URL --code CODE] | backfill [--dry-run] [--since YYYY-MM-DD]")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	srv := &satellite.Server{DB: e.db, Cfg: e.cfg}
	needServer := func() error {
		if e.cfg.Role != config.RoleServer {
			return fmt.Errorf("baton satellite %s runs on the server (role = %q here)", args[0], e.cfg.Role)
		}
		return nil
	}
	switch args[0] {
	case "pair":
		if len(args) != 2 {
			fmt.Fprintln(os.Stderr, "usage: baton satellite pair <name>")
			return 2
		}
		if err := needServer(); err != nil {
			return fail(err)
		}
		id, token, err := srv.PairDevice(args[1])
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(out, "paired %s as %s\n", args[1], id)
		fmt.Fprintln(out, "device token (shown once, only its hash is kept):")
		fmt.Fprintln(out, token)
		fmt.Fprintln(out, "On the Mac: set role = \"satellite\" and [satellite] server_url, device in ~/.config/baton/config.toml,")
		fmt.Fprintln(out, "then pipe the token in: pbpaste | baton satellite join")
		return 0
	case "devices":
		if err := needServer(); err != nil {
			return fail(err)
		}
		list, err := srv.Devices()
		if err != nil {
			return fail(err)
		}
		if len(args) > 1 && args[1] == "--json" {
			enc := json.NewEncoder(out)
			enc.SetIndent("", "  ")
			if err := enc.Encode(list); err != nil {
				return fail(err)
			}
			return 0
		}
		for _, d := range list {
			seen, st := "never", "active"
			if d.LastSeen != nil {
				seen = d.LastSeen.Format(time.RFC3339)
			}
			if d.Revoked {
				st = "revoked"
			}
			fmt.Fprintf(out, "%-12s %-16s %-8s last seen %s\n", d.ID, d.Name, st, seen)
		}
		return 0
	case "revoke":
		if len(args) != 2 {
			fmt.Fprintln(os.Stderr, "usage: baton satellite revoke <id>")
			return 2
		}
		if err := needServer(); err != nil {
			return fail(err)
		}
		if err := srv.Revoke(args[1]); err != nil {
			return fail(err)
		}
		fmt.Fprintf(out, "revoked %s: its token no longer works\n", args[1])
		return 0
	case "join":
		return satelliteJoinCmd(e, args[1:], out)
	case "backfill":
		return satelliteBackfill(e, args[1:], out)
	case "access":
		if len(args) != 1 {
			fmt.Fprintln(os.Stderr, "usage: baton satellite access   (client id and client secret on stdin, one per line; never arguments)")
			return 2
		}
		return satelliteAccess(e, out)
	}
	fmt.Fprintf(os.Stderr, "baton satellite: unknown subcommand %q\n", args[0])
	return 2
}

// satelliteHTTP is the client `join --code` uses; tests replace it.
var satelliteHTTP *http.Client

// satelliteJoinCmd is `baton satellite join`: with --server and --code it
// exchanges a pairing code; without flags it reads a device token on stdin
// (the original flow).
func satelliteJoinCmd(e *env, args []string, out io.Writer) int {
	fs := flag.NewFlagSet("satellite join", flag.ContinueOnError)
	server := fs.String("server", "", "server URL, https://<host>")
	code := fs.String("code", "", "pairing code from Add device (valid 10 minutes, used once)")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "usage: baton satellite join --server https://<host> --code <code>   (or: <token on stdin> | baton satellite join)")
		return 2
	}
	switch {
	case *server == "" && *code == "":
		return satelliteJoin(e, out)
	case *server == "" || *code == "":
		return fail(errors.New("give both --server and --code (the Add device dialog shows the full command)"))
	}
	return satelliteJoinCode(e, *server, *code, out)
}

// satelliteJoinCode exchanges a pairing code for this machine's device
// token, makes the config a satellite of the server and checks the link.
// The config is checked before the code is used, so a refusal keeps it valid.
func satelliteJoinCode(e *env, server, code string, out io.Writer) int {
	server = strings.TrimRight(strings.TrimSpace(server), "/")
	if err := config.CheckHTTPS(server); err != nil {
		return fail(fmt.Errorf("--server: %w", err))
	}
	if _, ok := satellite.NormalizePairCode(code); !ok {
		return fail(errors.New("--code: want the 10-character code from Add device, e.g. ABCDE-FGH12"))
	}
	path := config.DefaultPath()
	plan, err := config.PlanSatellite(path, server)
	if err != nil {
		return fail(err)
	}
	creds, err := credentialStore(e.cfg)
	if err != nil {
		return fail(err)
	}
	if !creds.Has(satellite.CredAccessClientID) || !creds.Has(satellite.CredAccessSecret) {
		fmt.Fprintln(out, "no Access service token stored; if Cloudflare Access protects the server, run `baton satellite access` first")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := satellite.RedeemCode(ctx, satelliteHTTP, creds, server, code)
	if err != nil {
		return fail(err)
	}
	where, err := credentials.SetWhere(creds, satellite.CredDeviceToken, res.Token)
	if err != nil {
		return fail(fmt.Errorf("paired as %s, but storing the device token failed (revoke it on the server and pair again): %w", res.DeviceID, err))
	}
	fmt.Fprintf(out, "paired as %s (%s); device token stored in %s\n", res.DeviceID, res.Name, where)
	msg, err := plan.Apply(res.Name)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintln(out, msg)
	cfg, err := config.Load(path)
	if err != nil {
		return fail(err)
	}
	if code := satellitePing(e.db, cfg, creds, out); code != 0 {
		return code
	}
	fmt.Fprintln(out, "restart baton serve so it runs as a satellite (on a Mac: launchctl kickstart -k gui/$(id -u)/com.baton.serve)")
	return 0
}

// satelliteJoin stores the device token read from stdin (never argv, never
// an echoing terminal) and checks the connection.
func satelliteJoin(e *env, out io.Writer) int {
	if e.cfg.Role != config.RoleSatellite || e.cfg.Satellite.ServerURL == "" {
		return fail(errors.New(`set role = "satellite" and [satellite] server_url in ~/.config/baton/config.toml first`))
	}
	if f, ok := satelliteStdin.(*os.File); ok {
		if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			return fail(errors.New("pipe the device token on stdin (pbpaste | baton satellite join); typing it would echo it"))
		}
	}
	line, err := bufio.NewReader(io.LimitReader(satelliteStdin, 4096)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fail(err)
	}
	token := strings.TrimSpace(line)
	if _, ok := satellite.TokenDevice(token); !ok {
		return fail(errors.New("that is not a device token; copy it from `baton satellite pair` on the server"))
	}
	creds, err := credentialStore(e.cfg)
	if err != nil {
		return fail(err)
	}
	where, err := credentials.SetWhere(creds, satellite.CredDeviceToken, token)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintln(out, "device token stored in "+where)
	for _, name := range []string{satellite.CredAccessClientID, satellite.CredAccessSecret} {
		if !creds.Has(name) {
			fmt.Fprintf(out, "missing credential %s: store the Access service token with `baton satellite access`\n", name)
		}
	}
	return satellitePing(e.db, e.cfg, creds, out)
}

// satelliteAccess stores the Cloudflare Access service token the satellite
// sends with every request: client id and client secret, one per line on
// stdin (never argv, never an echoing terminal).
//
// It works before the config names a server: on a new machine the order is
// `baton satellite access`, then `baton satellite join --server --code`
// (the code exchange already goes through Access).
func satelliteAccess(e *env, out io.Writer) int {
	if f, ok := satelliteStdin.(*os.File); ok {
		if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			return fail(errors.New("pipe the client id and secret on stdin, one per line; typing them would echo them"))
		}
	}
	rd := bufio.NewReader(io.LimitReader(satelliteStdin, 8192))
	var vals [2]string
	for i, what := range []string{"client id", "client secret"} {
		line, err := rd.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return fail(err)
		}
		vals[i] = strings.TrimSpace(line)
		if vals[i] == "" || strings.ContainsAny(vals[i], " \t") {
			return fail(fmt.Errorf("line %d must be the Access %s (one value per line, no spaces)", i+1, what))
		}
	}
	creds, err := credentialStore(e.cfg)
	if err != nil {
		return fail(err)
	}
	for i, name := range []string{satellite.CredAccessClientID, satellite.CredAccessSecret} {
		where, err := credentials.SetWhere(creds, name, vals[i])
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(out, "%s stored in %s\n", name, where)
	}
	fmt.Fprintln(out, "Access service token stored")
	if !creds.Has(satellite.CredDeviceToken) || e.cfg.Role != config.RoleSatellite || e.cfg.Satellite.ServerURL == "" {
		fmt.Fprintln(out, "next: `baton satellite join --server https://<server> --code <code>` with the code from Add device")
		return 0
	}
	return satellitePing(e.db, e.cfg, creds, out)
}

// satellitePing checks the connection with the stored credentials.
func satellitePing(db *state.DB, cfg config.Config, creds credentials.Store, out io.Writer) int {
	c := &satellite.Client{DB: db, Cfg: cfg, Creds: creds}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.Ping(ctx); err != nil {
		return fail(fmt.Errorf("connection check failed: %w", err))
	}
	fmt.Fprintln(out, "connected to", cfg.Satellite.ServerURL)
	return 0
}

// keyBackfillAt records when `baton satellite backfill` last queued history.
const keyBackfillAt = "sat_backfill_at"

// backfillPushWait bounds how long backfill sends the outbox itself; what
// is left goes with baton serve's next pushes.
const backfillPushWait = 15 * time.Minute

// satelliteBackfill sends the Mac's history (usage, brain events, finished
// runs; work projects with uploads off as day totals) to the server once.
func satelliteBackfill(e *env, args []string, out io.Writer) int {
	fs := flag.NewFlagSet("satellite backfill", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "count what would be sent; queue and send nothing")
	sinceArg := fs.String("since", "", "only history from this day on (YYYY-MM-DD, local time); default all")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "usage: baton satellite backfill [--dry-run] [--since YYYY-MM-DD]")
		return 2
	}
	if e.cfg.Role != config.RoleSatellite {
		return fail(fmt.Errorf("baton satellite backfill runs on the Mac (role = %q here)", e.cfg.Role))
	}
	var since time.Time
	if *sinceArg != "" {
		t, err := time.ParseInLocation("2006-01-02", *sinceArg, time.Local)
		if err != nil {
			return fail(fmt.Errorf("--since: want YYYY-MM-DD: %w", err))
		}
		since = t
	}
	creds, err := credentialStore(e.cfg)
	if err != nil {
		return fail(err)
	}
	c := &satellite.Client{DB: e.db, Cfg: e.cfg, Creds: creds, Outbox: &satellite.Outbox{DB: e.db},
		Prices: func() (usage.Prices, error) { return usage.LoadPrices(config.PricesPath()) }}
	ctx, cancel := context.WithTimeout(context.Background(), backfillPushWait)
	defer cancel()
	return runBackfill(ctx, e, c, *dry, since, out)
}

// runBackfill checks the server, counts or queues the history, prints the
// report and, unless dry, sends the outbox.
func runBackfill(ctx context.Context, e *env, c *satellite.Client, dry bool, since time.Time, out io.Writer) int {
	from := "all history"
	if !since.IsZero() {
		from = "history since " + since.Format("2006-01-02")
	}
	if prev := settings.Get(e.db, keyBackfillAt, ""); prev != "" {
		fmt.Fprintf(out, "previous backfill: %s (running it again is safe: the server stores each row once)\n", prev)
	}
	features, ferr := c.ServerFeatures(ctx)
	switch {
	case ferr != nil && dry:
		fmt.Fprintf(out, "server %s: not checked (%v)\n", e.cfg.Satellite.ServerURL, ferr)
	case ferr != nil:
		return fail(fmt.Errorf("server check: %w", ferr))
	case !satellite.HasFeature(features, satellite.FeatureBackfill) && dry:
		fmt.Fprintf(out, "server %s: too old for a backfill; deploy the new baton there first\n", e.cfg.Satellite.ServerURL)
	case !satellite.HasFeature(features, satellite.FeatureBackfill):
		return fail(fmt.Errorf("server %s is too old for a backfill (it would store brain events twice); deploy the new baton there first", e.cfg.Satellite.ServerURL))
	default:
		fmt.Fprintf(out, "server %s: ready for a backfill\n", e.cfg.Satellite.ServerURL)
	}
	b := &satellite.Backfill{DB: e.db, Cfg: e.cfg, Prices: c.Prices, Since: since}
	if !dry {
		b.Sink = c.Outbox
	}
	rep, err := b.Run()
	printBackfill(out, rep, from, dry)
	if err != nil {
		return fail(err)
	}
	if dry {
		return 0
	}
	if err := settings.Set(e.db, keyBackfillAt, time.Now().Format(time.RFC3339)); err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "queued %d items; sending them now\n", rep.Queued)
	perr := c.Push(ctx)
	left, lerr := c.Outbox.Len()
	if lerr != nil {
		return fail(lerr)
	}
	if perr != nil {
		fmt.Fprintf(out, "%d items still queued: baton serve sends them when the server answers\n", left)
		return fail(fmt.Errorf("send: %w", perr))
	}
	fmt.Fprintf(out, "sent; outbox has %d items\n", left)
	return 0
}

func printBackfill(out io.Writer, rep satellite.BackfillReport, from string, dry bool) {
	what := "backfill"
	if dry {
		what = "backfill (dry run)"
	}
	fmt.Fprintf(out, "%s of %s\n", what, from)
	tw := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "table\tclass\trows\tsend")
	sent := 0
	for _, l := range rep.Lines {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\n", l.Table, l.Class, l.Rows, l.Sent)
		sent += l.Sent
	}
	_ = tw.Flush()
	fmt.Fprintf(out, "%d items to send (work-totals rows go up only as day totals; unknown-project and server-homed rows stay)\n", sent)
}
