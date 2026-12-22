package satellite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/events"
	"baton/internal/planlimits"
	"baton/internal/projects"
	"baton/internal/safego"
	"baton/internal/settings"
	"baton/internal/spending"
	"baton/internal/state"
	"baton/internal/usage"
)

// Credential names the satellite reads.
const (
	CredDeviceToken    = "device-token"
	CredAccessClientID = "cf-access-client-id"
	CredAccessSecret   = "cf-access-client-secret"
)

// DefaultInterval is how often the Mac pushes and polls.
const DefaultInterval = 15 * time.Second

// APIError is a 4xx answer from the server with its message.
type APIError struct {
	Status int
	Msg    string
}

func (e *APIError) Error() string { return fmt.Sprintf("server refused (%d): %s", e.Status, e.Msg) }

// Client is the Mac side: it pushes the outbox, polls commands, proxies
// backlog calls for server-homed projects and talks to the server during a
// home move. Every request carries the Cloudflare Access service token and
// the device token.
type Client struct {
	DB    *state.DB
	Cfg   config.Config
	Creds credentials.Store
	HTTP  *http.Client
	// Apply performs a command with the existing actions (decide, move, run,
	// merge, send back, discard) and returns a short result.
	Apply  func(Command) (string, error)
	Outbox *Outbox
	Now    func() time.Time
	// Own is this Mac's dispatcher spend; nil = dispatch.SpentToday.
	Own func(now time.Time) (usd float64, codexRuns int)
	// Prices prices the totals; nil = the table at config.PricesPath().
	Prices   func() (usage.Prices, error)
	Interval time.Duration
	Logger   *slog.Logger
	// Exec runs git for the re-pointing of a forgejo remote after a rekey;
	// nil = DefaultExec.
	Exec ExecFunc
	// Mover answers the server's home_preview and home_move commands; nil
	// refuses them.
	Mover *Mover

	once sync.Once
	kick chan struct{}
	// running are the commands whose apply runs in the background (a home
	// move), by id: a poll that hands one over again must not treat its
	// pending row as an interrupted apply. bg owns those goroutines.
	runMu   sync.Mutex
	running map[string]bool
	// moving are the projects whose background move is running (the moves of
	// the Mover's own lock, e.g. from the local UI, show in Mover.Moving).
	moving map[string]bool
	bg     sync.WaitGroup
	pushMu sync.Mutex
	totals map[string]string // project id -> hash of the last queued totals

	linkMu   sync.Mutex
	lastLink linkMemo // last link state written to the settings table
}

func (c *Client) init() {
	c.once.Do(func() {
		c.kick = make(chan struct{}, 1)
		c.totals = map[string]string{}
		c.running = map[string]bool{}
		c.moving = map[string]bool{}
	})
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) log() *slog.Logger {
	if c.Logger != nil {
		return c.Logger
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// Notify asks the push loop to push now.
func (c *Client) Notify() {
	c.init()
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// PushLoop pushes every Interval and on Notify until ctx ends.
func (c *Client) PushLoop(ctx context.Context) {
	c.init()
	c.loop(ctx, c.kick, c.Push, "push")
}

// PollLoop polls commands every Interval until ctx ends.
func (c *Client) PollLoop(ctx context.Context) { c.loop(ctx, nil, c.Poll, "poll") }

func (c *Client) loop(ctx context.Context, kick <-chan struct{}, step func(context.Context) error, what string) {
	every := c.Interval
	if every <= 0 {
		every = DefaultInterval
	}
	t := time.NewTicker(every)
	defer t.Stop()
	var down offlineLog
	for {
		err := step(ctx)
		switch {
		case ctx.Err() != nil:
		case errors.Is(err, ErrUnreachable):
			// Offline: the outbox keeps everything. Said at Warn when it starts and every
			// offlineReminder while it lasts (not every 15 s), and once more when it ends.
			if msg, ok := down.failed(c.now()); ok {
				c.log().Warn("satellite "+what+": "+msg, "error", err)
			}
		case err != nil:
			c.log().Warn("satellite "+what, "error", err)
			down.ok()
		default:
			if d, was := down.recovered(c.now()); was {
				c.log().Info("satellite "+what+": server reachable again", "offline_for", d.Round(time.Second).String())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-kick:
		}
	}
}

// Push sends the outbox in order, 200 items per batch, until it is empty;
// with nothing queued it sends a heartbeat that only exchanges spend. A
// failed batch stays queued and is resent first next time.
func (c *Client) Push(ctx context.Context) error {
	c.init()
	c.pushMu.Lock()
	defer c.pushMu.Unlock()
	device, err := c.deviceID()
	if err != nil {
		return err
	}
	epoch, err := c.Outbox.Epoch()
	if err != nil {
		return err
	}
	if err := c.queueTotals(); err != nil {
		c.log().Warn("satellite totals", "error", err)
	}
	// The cap is enforced here, in the loop that runs every 15 s whether or not the server
	// answers, not only by the weekly prune: an outage must not grow the queue for days.
	if n, err := c.Outbox.Cap(c.Cfg.Retention.OutboxMax); err != nil {
		c.log().Warn("satellite outbox cap", "error", err)
	} else if n > 0 {
		c.log().Warn("satellite outbox over its cap: the oldest items were dropped", "dropped", n, "cap", c.Cfg.Retention.OutboxMax)
	}
	sent := false
	for {
		items, err := c.Outbox.Pending(200)
		if err != nil {
			return err
		}
		if len(items) == 0 && sent {
			return nil
		}
		b := Batch{V: Version, Device: device, Epoch: epoch, Items: []BatchItem{}, Spend: c.ownSpend()}
		for _, it := range items {
			red, ok, err := c.redact(it)
			if err != nil {
				return err
			}
			if ok {
				b.Items = append(b.Items, BatchItem{Seq: it.Seq, Kind: it.Kind, Payload: red})
			}
		}
		if len(b.Items) > 0 {
			b.Seq = b.Items[0].Seq
		}
		var res BatchResponse
		if err := c.request(ctx, http.MethodPost, "/api/sat/batch", b, &res); err != nil {
			return err
		}
		if res.V != Version {
			return fmt.Errorf("server answered batch version %d, want %d", res.V, Version)
		}
		if len(items) > 0 {
			if err := c.Outbox.Done(items[len(items)-1].Seq); err != nil {
				return err
			}
		}
		if err := storeSpend(c.DB, ServerDevice, res.Spend, c.now()); err != nil {
			return err
		}
		if err := c.storeShared(res.Shared); err != nil {
			return err
		}
		sent = true
	}
}

func (c *Client) ownSpend() *Spend {
	sp := ownSpend(c.DB, c.now(), spending.Location(c.DB, c.Cfg), c.Own)
	return &sp
}

// storeShared keeps what the server shares: its spending limits (the Mac's
// dispatcher uses them before its own) and its plan-limit readings. Invalid
// limits are logged and the previous ones stay.
func (c *Client) storeShared(sh Shared) error {
	if sh.Limits != nil {
		if err := spending.StoreServer(c.DB, *sh.Limits, c.now()); err != nil {
			c.log().Warn("satellite: server spending limits refused", "error", err)
		}
	}
	if sh.Zone != "" {
		if err := spending.StoreServerZone(c.DB, sh.Zone); err != nil {
			c.log().Warn("satellite: server time zone refused", "error", err)
		}
	}
	for _, r := range sh.PlanLimits {
		r.Source = planlimits.SourceServer
		if err := planlimits.Record(c.DB, r, c.now()); err != nil {
			if errors.Is(err, planlimits.ErrImplausible) {
				c.log().Warn("satellite: server plan-limit reading refused", "error", err)
				continue
			}
			return err
		}
	}
	return nil
}

// scope resolves the redaction scope of a project id.
func (c *Client) scope(projectID string) (Scope, error) {
	if projectID == "" {
		return Scope{}, nil
	}
	p, err := projects.Get(c.DB, projectID)
	if err != nil {
		return Scope{}, fmt.Errorf("project %s: %w", projectID, err)
	}
	if !c.Cfg.IsWork(p.Profile) {
		return Scope{}, nil
	}
	h, err := GetHome(c.DB, p.ID)
	if err != nil {
		return Scope{}, err
	}
	ps, err := Pseudonym(c.DB, c.Cfg.WorkProfile(), p.ID)
	if err != nil {
		return Scope{}, err
	}
	return Scope{Work: true, Upload: h.Upload, Pseudonym: ps}, nil
}

// redact applies Redact with the project's current settings. An item of an
// unknown project is dropped: it may be a work project.
func (c *Client) redact(it BatchItem) (json.RawMessage, bool, error) {
	sc, err := c.scope(payloadProject(it.Payload))
	if errors.Is(err, projects.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	out, ok := Redact(it.Kind, it.Payload, sc)
	return out, ok, nil
}

// queueTotals enqueues each work project's totals when they changed.
func (c *Client) queueTotals() error {
	prices := c.Prices
	if prices == nil {
		prices = func() (usage.Prices, error) { return usage.LoadPrices(config.PricesPath()) }
	}
	pr, err := prices()
	if err != nil {
		return fmt.Errorf("price table: %w", err)
	}
	list, err := BuildTotals(c.DB, c.Cfg, c.now(), pr)
	if err != nil {
		return err
	}
	for _, t := range list {
		b, err := json.Marshal(t)
		if err != nil {
			return err
		}
		// The upload switch is part of the hash: totals go under the real id
		// with uploads on and under the pseudonym with them off, so switching
		// sends them again (the server withdrew the other form).
		if up, err := GetHome(c.DB, t.ProjectID); err == nil && up.Upload {
			b = append(b, "+upload"...)
		}
		sum := sha256.Sum256(b)
		h := hex.EncodeToString(sum[:])
		if c.totals[t.ProjectID] == h {
			continue
		}
		if err := c.Outbox.Enqueue(KindTotals, t); err != nil {
			return err
		}
		c.totals[t.ProjectID] = h
	}
	return nil
}

// Poll fetches commands, applies each once (refusing expired ones) and
// acknowledges it; it also records the homes and spend the server reports.
func (c *Client) Poll(ctx context.Context) error {
	var pr PollResponse
	if err := c.request(ctx, http.MethodGet, "/api/sat/commands", nil, &pr); err != nil {
		return err
	}
	if pr.V != Version {
		return fmt.Errorf("server answered poll version %d, want %d", pr.V, Version)
	}
	if err := storeSpend(c.DB, ServerDevice, pr.Spend, c.now()); err != nil {
		return err
	}
	if err := c.storeShared(pr.Shared); err != nil {
		return err
	}
	var errs []error
	for _, h := range pr.Homes {
		if h.Home == HomeServer && h.LocalID != "" {
			if err := c.followRekey(ctx, h); err != nil {
				// This home keeps its old key and is retried next poll; the
				// other homes and the commands are not held up by it.
				c.log().Warn("satellite: forgejo remote not re-pointed", "project", h.LocalID, "key", h.Key, "error", err)
				errs = append(errs, fmt.Errorf("home %s: %w", h.Key, err))
				continue
			}
			if err := setHome(c.DB, h.LocalID, HomeServer, h.Key); err != nil {
				return err
			}
		}
	}
	for _, cmd := range pr.Commands {
		if err := c.handle(ctx, cmd); err != nil {
			errs = append(errs, fmt.Errorf("command %s: %w", cmd.ID, err))
		}
	}
	return errors.Join(errs...)
}

// followRekey re-points this Mac's forgejo remote when the server moved the
// project to another repo (`baton home rekey`): the key the server reports
// differs from the one stored and it sends the new SSH URL. It acts only on a
// project that exists here with a forgejo remote; only git's "No such remote"
// counts as a missing remote (nothing to re-point). The URL's host must be one
// of the server's Forgejo hosts (HomeInfo). Any other failure is returned and
// the caller keeps the old key, so the next poll retries.
func (c *Client) followRekey(ctx context.Context, h Home) error {
	old, err := GetHome(c.DB, h.LocalID)
	if err != nil {
		return err
	}
	if old.Home != HomeServer || old.ForgejoRepo == "" || old.ForgejoRepo == h.Key || h.CloneURL == "" {
		return nil
	}
	if !safeRemoteURL(h.CloneURL) {
		return fmt.Errorf("server sent an unsafe forgejo URL for %s; not applied", h.Key)
	}
	p, err := projects.Get(c.DB, h.LocalID)
	if err != nil || !p.Git {
		return nil
	}
	info, err := c.HomeInfo(ctx)
	if err != nil {
		return fmt.Errorf("ask the server for its Forgejo hosts: %w", err)
	}
	if host := remoteHost(h.CloneURL); host == "" || !slices.ContainsFunc(info.Hosts, func(x string) bool { return strings.EqualFold(x, host) }) {
		return fmt.Errorf("server sent a forgejo URL on %q, which is not one of its Forgejo hosts; not applied", host)
	}
	exec := c.Exec
	if exec == nil {
		exec = DefaultExec
	}
	cur, err := exec(ctx, p.Path, "git", "remote", "get-url", "forgejo")
	if err != nil {
		if strings.Contains(strings.ToLower(string(cur)), "no such remote") {
			return nil // no forgejo remote on this Mac: nothing to re-point
		}
		return fmt.Errorf("read the forgejo remote of %s: %w: %s", p.Name, err, strings.TrimSpace(string(cur)))
	}
	if strings.TrimSpace(string(cur)) != h.CloneURL {
		if out, err := exec(ctx, p.Path, "git", "remote", "set-url", "forgejo", h.CloneURL); err != nil {
			return fmt.Errorf("re-point forgejo remote of %s: %w: %s", p.Name, err, strings.TrimSpace(string(out)))
		}
	}
	_ = events.Record(c.DB, "home", p.ID, fmt.Sprintf("%s: server moved it from %s to %s; forgejo remote re-pointed", p.Name, old.ForgejoRepo, h.Key))
	return nil
}

// remoteHost is the host name of an ssh:// or scp-like URL ("" if none).
func remoteHost(u string) string {
	if strings.Contains(u, "://") {
		pu, err := url.Parse(u)
		if err != nil {
			return ""
		}
		return pu.Hostname()
	}
	if m := scpRemoteRe.FindStringSubmatch(u); m != nil {
		return m[1]
	}
	return ""
}

// safeRemoteURL accepts an ssh:// or scp-like URL without credentials and
// without git's command transports (ext::), for a remote the server named.
func safeRemoteURL(u string) bool {
	if u == "" || strings.HasPrefix(u, "-") || strings.ContainsAny(u, " \t\r\n") || strings.Contains(u, "::") {
		return false
	}
	if rest, ok := strings.CutPrefix(u, "ssh://"); ok {
		if at := strings.Index(rest, "@"); at >= 0 && strings.Contains(rest[:at], ":") {
			return false // user:password@
		}
		return true
	}
	return !strings.Contains(u, "://") && scpRemoteRe.MatchString(u)
}

// ResultInterrupted is the ack of a command the Mac was applying when it
// stopped: it may or may not have taken effect, so it is not applied again.
const ResultInterrupted = "interrupted: the Mac stopped while applying it; not re-applied, check the item on the Mac"

// handle applies a command at most once. It is recorded as pending (result
// NULL) before it is applied and its result is stored before the ack, so a
// lost ack only repeats the ack, and a crash during the apply leaves a
// pending row that is acknowledged as ResultInterrupted instead of being
// applied twice.
func (c *Client) handle(ctx context.Context, cmd Command) error {
	c.init()
	var stored sql.NullString
	err := c.DB.QueryRow(`SELECT result FROM sat_commands WHERE id = ?`, cmd.ID).Scan(&stored)
	result := stored.String
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := c.DB.Exec(`INSERT INTO sat_commands (id, device, project_key, kind, payload, created) VALUES (?, ?, ?, ?, ?, ?)`,
			cmd.ID, ServerDevice, cmd.ProjectKey, cmd.Kind, string(cmd.Payload), cmd.Created); err != nil {
			return fmt.Errorf("record command: %w", err)
		}
		if cmd.Kind == CmdHomeMove {
			// A move takes minutes: it must not hold up the poll (pauses, other commands). It
			// records its result and acks when done; a lost ack is repeated by the next poll.
			c.startBackground(ctx, cmd)
			return nil
		}
		result = c.decide(ctx, cmd)
		if err := c.recordResult(cmd.ID, result); err != nil {
			return err
		}
	case err != nil:
		return fmt.Errorf("read result: %w", err)
	case !stored.Valid:
		if c.isRunning(cmd.ID) {
			return nil // still applying in the background: not interrupted, not applied again
		}
		result = ResultInterrupted
		if err := c.recordResult(cmd.ID, result); err != nil {
			return err
		}
	}
	return c.request(ctx, http.MethodPost, "/api/sat/commands/"+cmd.ID+"/ack", AckRequest{Result: result}, nil)
}

// moveRunning reports whether a home move of project (a local id) is running on this Mac.
func (c *Client) moveRunning(project string) bool {
	c.init()
	c.runMu.Lock()
	moving := c.moving[project]
	c.runMu.Unlock()
	return moving || (c.Mover != nil && c.Mover.Moving(project))
}

// anyMoveRunning reports whether any home move runs on this Mac.
func (c *Client) anyMoveRunning() bool {
	c.init()
	c.runMu.Lock()
	n := len(c.moving)
	c.runMu.Unlock()
	return n > 0 || (c.Mover != nil && c.Mover.moveHeld())
}

func (c *Client) isRunning(id string) bool {
	c.runMu.Lock()
	defer c.runMu.Unlock()
	return c.running[id]
}

// startBackground applies cmd in its own goroutine (owned by bg; Wait joins it).
func (c *Client) startBackground(ctx context.Context, cmd Command) {
	_, project, _ := strings.Cut(cmd.ProjectKey, "/")
	c.runMu.Lock()
	c.running[cmd.ID] = true
	c.moving[project] = true // before the next command of this poll is decided
	c.runMu.Unlock()
	c.bg.Add(1)
	go func() {
		defer c.bg.Done()
		defer func() {
			c.runMu.Lock()
			delete(c.running, cmd.ID)
			delete(c.moving, project)
			c.runMu.Unlock()
		}()
		var result string
		if safego.Do("satellite command "+cmd.ID, func() { result = c.decide(ctx, cmd) }) {
			result = "error: internal error (panic); see the log"
		}
		if err := c.recordResult(cmd.ID, result); err != nil {
			c.log().Error("satellite: result of a background command not recorded", "command", cmd.ID, "error", err)
			return
		}
		if err := c.request(ctx, http.MethodPost, "/api/sat/commands/"+cmd.ID+"/ack", AckRequest{Result: result}, nil); err != nil && ctx.Err() == nil {
			c.log().Warn("satellite: ack of a background command not sent, the next poll repeats it", "command", cmd.ID, "error", err)
		}
	}()
}

// Wait blocks until every background command has finished (tests, shutdown).
func (c *Client) Wait() { c.bg.Wait() }

func (c *Client) recordResult(id, result string) error {
	if _, err := c.DB.Exec(`UPDATE sat_commands SET result = ?, acked = ? WHERE id = ?`, result, c.now().Unix(), id); err != nil {
		return fmt.Errorf("record result: %w", err)
	}
	return nil
}

// decide applies a valid command and returns its result text.
func (c *Client) decide(ctx context.Context, cmd Command) string {
	if cmd.Expired(c.now()) {
		return "expired: not applied (older than " + ttlWords(cmd.Kind) + ")"
	}
	if !commandKinds[cmd.Kind] {
		return fmt.Sprintf("refused: unknown command %q", cmd.Kind)
	}
	if cmd.Kind == CmdDispatch {
		var pl CommandPayload
		if json.Unmarshal(cmd.Payload, &pl) == nil && pl.Action == "resume" && c.anyMoveRunning() {
			// pausing is always fine; starting the dispatcher while a move pushes could start a run in the moving project
			return "refused: a move is running on this Mac; resume the dispatcher when it has finished"
		}
		return c.applyDispatch(cmd)
	}
	_, local, _ := strings.Cut(cmd.ProjectKey, "/")
	if isPseudonym(c.Cfg.WorkProfile(), local) {
		return "refused: uploads are off for this project; answer it on the Mac"
	}
	p, err := projects.Get(c.DB, local)
	if err != nil {
		return "refused: unknown project " + cmd.ProjectKey
	}
	h, err := GetHome(c.DB, p.ID)
	if err != nil {
		return "error: " + err.Error()
	}
	switch {
	case h.Home == HomeServer:
		return "refused: " + p.Name + " is homed on the server"
	case c.Cfg.IsWork(p.Profile) && !h.Upload:
		// whatever the key: a project whose uploads are off is answered on the Mac, and the answer never names it
		return "refused: uploads are off for this project; answer it on the Mac"
	case !PlacementKinds[cmd.Kind] && c.moveRunning(p.ID):
		// the move is pushing this project's branches and will change its home: nothing else is
		// applied to it meanwhile (a run, a merge, a new item would race the move)
		return "refused: a move of this project is running; try again when it has finished"
	case PlacementKinds[cmd.Kind]:
		return c.applyPlacement(ctx, cmd, p, h)
	case c.Apply == nil:
		return "refused: this Mac does not apply commands"
	}
	res, err := c.Apply(cmd)
	if err != nil {
		return "error: " + err.Error()
	}
	if res == "" {
		res = "ok"
	}
	return res
}

// applyDispatch pauses or resumes this Mac's dispatcher, as the pause
// switch in its own UI does.
func (c *Client) applyDispatch(cmd Command) string {
	var pl CommandPayload
	if json.Unmarshal(cmd.Payload, &pl) != nil || (pl.Action != "pause" && pl.Action != "resume") {
		return `refused: dispatch command needs action "pause" or "resume"`
	}
	if err := settings.SetDispatchPaused(c.DB, pl.Action == "pause"); err != nil {
		return "error: " + err.Error()
	}
	_ = events.Record(c.DB, "backlog", "", "dispatcher "+pl.Action+"d from the server")
	return "dispatcher " + pl.Action + "d"
}

// Homed reports whether p's backlog lives on the server (mcpserver.RemoteBacklog).
// An unreadable home counts as homed, so nothing is written locally by mistake.
func (c *Client) Homed(p projects.Project) bool {
	h, err := GetHome(c.DB, p.ID)
	return err != nil || h.Home == HomeServer
}

// Backlog runs a backlog tool on the server (mcpserver.RemoteBacklog). An
// unreachable server returns ErrUnreachable; nothing is written locally.
func (c *Client) Backlog(ctx context.Context, p projects.Project, op string, args any) (json.RawMessage, string, error) {
	h, err := GetHome(c.DB, p.ID)
	if err != nil {
		return nil, "", err
	}
	if h.ForgejoRepo == "" {
		return nil, "", fmt.Errorf("%s is homed on the server but its repo key is unknown; check `baton home status`", p.Name)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, "", err
	}
	var res BacklogResponse
	if err := c.request(ctx, http.MethodPost, "/api/sat/backlog/"+op, BacklogRequest{Project: h.ForgejoRepo, Args: raw}, &res); err != nil {
		var ae *APIError
		if errors.As(err, &ae) {
			return nil, "", errors.New(ae.Msg)
		}
		return nil, "", err
	}
	return res.Result, res.Summary, nil
}

// EnsureHome asks the server for the project's Forgejo repo (HomeAPI).
func (c *Client) EnsureHome(ctx context.Context, owner, name, localID string) (HomeMoveResponse, error) {
	var res HomeMoveResponse
	err := c.request(ctx, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: name, LocalID: localID, Owner: owner}, &res)
	return res, err
}

// CloneHome asks the server to clone the pushed repo (HomeAPI).
func (c *Client) CloneHome(ctx context.Context, key string) (HomeCloneResponse, error) {
	var res HomeCloneResponse
	err := c.request(ctx, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: key}, &res)
	return res, err
}

// Ping checks the credentials and the connection without applying anything.
func (c *Client) Ping(ctx context.Context) error {
	var pr PollResponse
	return c.request(ctx, http.MethodGet, "/api/sat/commands", nil, &pr)
}

// ServerFeatures asks the server what it supports beyond Version with a
// heartbeat batch (no items; it only exchanges spend, as Push does when
// the outbox is empty). An older server answers none.
func (c *Client) ServerFeatures(ctx context.Context) ([]string, error) {
	device, err := c.deviceID()
	if err != nil {
		return nil, err
	}
	epoch, err := c.Outbox.Epoch()
	if err != nil {
		return nil, err
	}
	var res BatchResponse
	b := Batch{V: Version, Device: device, Epoch: epoch, Items: []BatchItem{}, Spend: c.ownSpend()}
	if err := c.request(ctx, http.MethodPost, "/api/sat/batch", b, &res); err != nil {
		return nil, err
	}
	if res.V != Version {
		return nil, fmt.Errorf("server answered batch version %d, want %d", res.V, Version)
	}
	return res.Features, nil
}

func (c *Client) deviceID() (string, error) {
	tok, err := c.Creds.Get(CredDeviceToken)
	if err != nil {
		return "", fmt.Errorf("device token not set (run `baton satellite join`): %w", err)
	}
	id, ok := TokenDevice(tok)
	if !ok {
		return "", errors.New("device token malformed; pair the device again")
	}
	return id, nil
}

// request sends one JSON request. Network errors, timeouts and 5xx answers
// are ErrUnreachable; 4xx answers are *APIError; redirects are not followed
// (Cloudflare Access sends one when the service token is wrong).
func (c *Client) request(ctx context.Context, method, path string, body, out any) error {
	tok, err := c.Creds.Get(CredDeviceToken)
	if err != nil {
		return fmt.Errorf("device token not set (run `baton satellite join`): %w", err)
	}
	base := strings.TrimRight(c.Cfg.Satellite.ServerURL, "/")
	if base == "" {
		return errors.New("satellite.server_url is not configured")
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if id, err := c.Creds.Get(CredAccessClientID); err == nil {
		req.Header.Set("CF-Access-Client-Id", id)
	}
	if sec, err := c.Creds.Get(CredAccessSecret); err == nil {
		req.Header.Set("CF-Access-Client-Secret", sec)
	}
	hc := http.Client{Timeout: 30 * time.Second}
	if c.HTTP != nil {
		hc = *c.HTTP
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		c.log().Debug("satellite request", "path", path, "error", err)
		c.link(false, "network error or timeout")
		return ErrUnreachable
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		c.link(false, "answer cut off")
		return ErrUnreachable
	}
	switch {
	case resp.StatusCode >= 500:
		c.link(false, fmt.Sprintf("server answered %d", resp.StatusCode))
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		c.link(false, "Cloudflare Access refused the service token")
	case resp.StatusCode == http.StatusUnauthorized:
		c.link(false, "device token rejected")
	default:
		c.link(true, "") // an answer, a refused request included: the server is there
	}
	switch {
	case resp.StatusCode >= 500:
		return ErrUnreachable
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return &APIError{Status: resp.StatusCode, Msg: "redirected (Cloudflare Access refused the service token?); check cf-access-client-id and cf-access-client-secret"}
	case resp.StatusCode == http.StatusUnauthorized:
		return &APIError{Status: resp.StatusCode, Msg: "device token rejected (revoked?); pair this Mac again"}
	case resp.StatusCode >= 400:
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(data, &e) != nil || e.Error == "" {
			e.Error = http.StatusText(resp.StatusCode)
		}
		return &APIError{Status: resp.StatusCode, Msg: e.Error}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("server answer for %s: %w", path, err)
	}
	return nil
}

// offlineReminder is how often a loop that stays offline repeats its warning.
const offlineReminder = 10 * time.Minute

// offlineLog decides when a loop that cannot reach the server says so.
type offlineLog struct {
	since, said time.Time
}

// failed records a failed step and reports whether to log it, with the text.
func (o *offlineLog) failed(now time.Time) (string, bool) {
	if o.since.IsZero() {
		o.since, o.said = now, now
		return "server unreachable, queueing", true
	}
	if now.Sub(o.said) >= offlineReminder {
		o.said = now
		return "server still unreachable for " + now.Sub(o.since).Round(time.Minute).String(), true
	}
	return "", false
}

// recovered reports a successful step after an outage and how long it lasted.
func (o *offlineLog) recovered(now time.Time) (time.Duration, bool) {
	if o.since.IsZero() {
		return 0, false
	}
	d := now.Sub(o.since)
	*o = offlineLog{}
	return d, true
}

// ok ends an outage without a message (the server answered, with an error).
func (o *offlineLog) ok() { *o = offlineLog{} }
