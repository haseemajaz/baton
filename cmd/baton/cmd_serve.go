package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"baton/internal/agents"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/notify"
	"baton/internal/projects"
	"baton/internal/state"
	"baton/internal/web"
)

func init() {
	register("serve", "run the web UI and API on 127.0.0.1 [--port 7420]", cmdServe)
}

// auditStore adapts internal/audit to the web API; set by the audit wiring.
var auditStore func(e *env) web.AuditStore

func cmdServe(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	port := fs.Int("port", 0, "port (default from config, 7420)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	if err := config.Validate(e.cfg); err != nil {
		return fail(fmt.Errorf("config %s: %w", config.DefaultPath(), err))
	}
	if *port == 0 {
		*port = e.cfg.Port
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Lock first: a second serve must not touch runs or loops.
	release, err := lockServe(e.cfg.DataDir)
	if err != nil {
		return fail(err)
	}
	defer release()
	if err := firstStart(e, log); err != nil {
		return fail(err)
	}
	if e.cfg.Headless() {
		// An older serve (before the lock) may still hold the port: probe it.
		probe, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
		if err != nil {
			return fail(fmt.Errorf("headless serve: port %d is taken (an older baton serve still running?): %w", *port, err))
		}
		_ = probe.Close()
		return serveHeadless(ctx, stop, e, log)
	}
	// Every role binds loopback only; cloudflared reaches the server locally.
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		return fail(err)
	}
	sv, err := buildServe(ctx, e, log, *port, serveDeps{})
	if err != nil {
		_ = ln.Close()
		return fail(err)
	}
	srv := newHTTPServer(sv.handler)
	sv.start(ctx)
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	fmt.Fprintf(out, "baton UI on http://%s (role %s)\n", ln.Addr(), roleName(e.cfg.Role))
	err = srv.Serve(ln)
	stop() // a failed Serve must also stop the loops and the runs
	waitRuns(sv.d, log, runShutdownWait)
	sv.close(log)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fail(err)
	}
	return 0
}

// HTTP server limits. A slow client cannot hold a connection open for ever: headers within
// 10 s, the whole request (the largest is a satellite batch) within 60 s, an answer written
// within 10 min (the slowest are a model call of Ask and a git push of a merge), an idle
// keep-alive connection closed after 2 min. The UI's event stream clears its own write
// deadline (web.Server.events). Headers are capped at 64 KiB.
const (
	httpReadHeaderTimeout = 10 * time.Second
	httpReadTimeout       = 60 * time.Second
	httpWriteTimeout      = 10 * time.Minute
	httpIdleTimeout       = 2 * time.Minute
	httpMaxHeaderBytes    = 64 << 10
)

func newHTTPServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       httpIdleTimeout,
		MaxHeaderBytes:    httpMaxHeaderBytes,
	}
}

// serveHeadless runs the satellite without the HTTP listener (no local
// UI, config.Config.Headless). Every loop runs as with the UI: the
// dispatcher for Mac-homed projects, ingest, the outbox export and push,
// and the server's commands.
func serveHeadless(ctx context.Context, stop context.CancelFunc, e *env, log *slog.Logger) int {
	sv, err := buildServe(ctx, e, log, 0, serveDeps{})
	if err != nil {
		return fail(err)
	}
	runHeadless(ctx, sv, log)
	stop()
	waitRuns(sv.d, log, runShutdownWait)
	sv.close(log)
	return 0
}

// runHeadless starts the loops and blocks until ctx ends.
func runHeadless(ctx context.Context, sv *serve, log *slog.Logger) {
	log.Info("baton serve runs headless: no local UI; dispatcher, ingest and server sync running",
		"role", sv.cfg.Role, "server", sv.cfg.Satellite.ServerURL, "device", sv.cfg.Satellite.Device)
	sv.start(ctx)
	<-ctx.Done()
}

// vaultAbsentButOptional reports that no vault is expected (config.VaultOptional) and the folder
// really is missing. Only the vault's own folder counts: a missing note inside an existing vault
// is a real problem and stays reported.
func vaultAbsentButOptional(cfg config.Config) bool {
	if !cfg.VaultOptional() {
		return false
	}
	_, err := os.Stat(cfg.VaultPath)
	return errors.Is(err, fs.ErrNotExist)
}

func roleName(r string) string {
	if r == "" {
		return config.RoleLocal
	}
	return r
}

// runShutdownWait bounds how long serve waits for runs after a stop. Their
// context is cancelled, so the agents are killed and each run records
// "run interrupted" (item Blocked); a run still busy after this is failed by
// dispatch.Recover on the next start.
const runShutdownWait = 10 * time.Second

// clientShutdownWait bounds how long serve waits for the satellite client's
// background commands (a home move) at shutdown.
const clientShutdownWait = 10 * time.Second

func waitRuns(d *dispatch.Dispatcher, log *slog.Logger, max time.Duration) {
	if !boundedWait(d.Wait, max) {
		log.Warn("runs still finishing at shutdown; the next start marks them interrupted")
	}
}

// boundedWait runs wait and reports whether it returned within max. A wait
// that does not return is left behind (it only ends the process's patience,
// not the work): shutdown never hangs on it.
func boundedWait(wait func(), max time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(max):
		return false
	}
}

// notifier returns a best-effort notification sender that honours the
// notify setting (UI toggle, else config dispatch.notify): osascript on a
// Mac, Telegram in the server role (notify.For).
func notifier(e *env, log *slog.Logger, sender notify.Sender) func(title, body string) {
	return func(title, body string) {
		if !notify.Enabled(e.db, e.cfg) {
			return
		}
		if err := sender.Send(title, body); err != nil {
			log.Warn("notify", "err", err)
		}
	}
}

func projectName(e *env, id string) string {
	if p, err := projects.Get(e.db, id); err == nil {
		return p.Name
	}
	return id
}

// refresh rescans projects, keeps the baton repo tracked, links brain notes and ingests usage.
func refresh(ctx context.Context, e *env, log *slog.Logger, rt *web.Runtime) {
	if _, err := scan(e); err != nil {
		log.Warn("scan", "err", err)
	} else {
		rt.Scanned(time.Now())
	}
	if p, ok := projects.ForPath(e.db, e.cfg.BatonRepo); ok && p.Track == projects.TrackNew {
		_ = projects.SetTrack(e.db, p.ID, projects.TrackTracked)
	}
	// A local install that never named a vault has none to link: nothing to warn about. A vault
	// the owner named (or any other role) that is not there is still a warning.
	if !vaultAbsentButOptional(e.cfg) {
		if _, err := autoLink(e); err != nil {
			log.Warn("brain autolink", "err", err)
		}
	}
	_, err := ingest(ctx, e)
	if err != nil {
		log.Warn("ingest", "err", err)
	}
	rt.Ingested(time.Now(), err)
}

// agentLoop ingests the Claude hook spool every second and Codex rollouts
// every 5 seconds, and turns session state changes and brain use into
// activity events (SSE) and approval notifications.
func agentLoop(ctx context.Context, e *env, log *slog.Logger, live *web.Live, rt *web.Runtime) {
	resolve := agents.ResolverFor(e.db)
	sources := usageSources(e.cfg)
	var spoolErr, codexErr error
	spool := func() int {
		n, err := agents.IngestSpool(e.db, e.cfg.DataDir, resolve)
		logChange(log, "hook spool ingest", spoolErr, err)
		spoolErr = err
		rt.Spooled(errors.Join(spoolErr, codexErr))
		return n
	}
	codex := func() {
		var errs []error
		for _, src := range sources {
			if src.CodexDir != "" {
				errs = append(errs, agents.IngestCodex(e.db, src.CodexDir, resolve, time.Now()))
			}
			if src.RunLogs != "" {
				errs = append(errs, agents.IngestCodexRuns(e.db, src.RunLogs, resolve, time.Now()))
			}
		}
		err := errors.Join(errs...)
		logChange(log, "codex ingest", codexErr, err)
		codexErr = err
		rt.Spooled(errors.Join(spoolErr, codexErr))
	}
	var syncErr error
	lastSync := time.Time{}
	sync := func() {
		err := live.Sync()
		logChange(log, "live events", syncErr, err)
		syncErr, lastSync = err, time.Now()
	}
	// Catch up first, then prime: what happened while serve was down is not
	// replayed as live events.
	spool()
	codex()
	sync()
	fast := time.NewTicker(time.Second)
	slow := time.NewTicker(5 * time.Second)
	defer fast.Stop()
	defer slow.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-fast.C:
			if n := spool(); n > 0 || time.Since(lastSync) >= 5*time.Second {
				sync()
			}
		case <-slow.C:
			codex()
			sync()
		}
	}
}

// logChange logs an error once when it appears or changes, and its recovery.
func logChange(log *slog.Logger, what string, prev, cur error) {
	switch {
	case cur != nil && (prev == nil || prev.Error() != cur.Error()):
		log.Warn(what, "err", cur)
	case cur == nil && prev != nil:
		log.Info(what + " recovered")
	}
}

// dispatchLoop lets the dispatcher start eligible @agent items every 30 s.
func dispatchLoop(ctx context.Context, d *dispatch.Dispatcher, log *slog.Logger) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			started, err := d.Tick(ctx)
			if err != nil {
				log.Warn("dispatch tick", "err", err)
			}
			d.Beat() // the tick ran (even with nothing to start): `baton health` watches this
			for _, r := range started {
				log.Info("run started", "run", r.ID, "project", r.ProjectID, "item", r.ItemID, "tool", r.Tool, "branch", r.Branch)
			}
		}
	}
}

// backlogWatcher reports BACKLOG.md files of tracked projects that changed or appeared between
// two scans. The first scan only records what is there.
type backlogWatcher struct {
	db       *state.DB
	onChange func(projects.Project) // nil = none
	seen     map[string]time.Time
}

func (w *backlogWatcher) scan() {
	t := projects.TrackTracked
	list, err := projects.List(w.db, projects.Filter{Track: &t})
	if err != nil {
		return
	}
	priming := w.seen == nil
	if priming {
		w.seen = map[string]time.Time{}
	}
	for _, p := range list {
		st, err := os.Stat(filepath.Join(p.Path, "BACKLOG.md"))
		if err != nil {
			continue
		}
		prev, ok := w.seen[p.ID]
		w.seen[p.ID] = st.ModTime()
		if priming || (ok && !st.ModTime().After(prev)) {
			continue
		}
		_ = events.Record(w.db, "backlog", p.ID, "BACKLOG.md changed")
		if w.onChange != nil {
			w.onChange(p)
		}
	}
}

// loop refreshes every 5 minutes and reports BACKLOG.md edits made outside
// baton every 15 seconds. onBacklog (server role: the Bookkeeper) is told of
// every BACKLOG.md change, whoever made it (UI, MCP, satellite proxy,
// dispatcher); nil = none.
func loop(ctx context.Context, e *env, log *slog.Logger, rt *web.Runtime, onBacklog func(projects.Project)) {
	slow := time.NewTicker(5 * time.Minute)
	fast := time.NewTicker(15 * time.Second)
	defer slow.Stop()
	defer fast.Stop()
	w := &backlogWatcher{db: e.db, onChange: onBacklog}
	w.scan()
	for {
		select {
		case <-ctx.Done():
			return
		case <-slow.C:
			refresh(ctx, e, log, rt)
		case <-fast.C:
			w.scan()
			// Live sessions show up within a minute: ingest is cheap when little changed.
			_, err := ingest(ctx, e)
			if err != nil {
				log.Warn("ingest", "err", err)
			}
			rt.Ingested(time.Now(), err)
		}
	}
}
