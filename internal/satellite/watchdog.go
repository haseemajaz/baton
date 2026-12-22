package satellite

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"baton/internal/state"
)

// Alert delivers one watchdog message (a macOS notification, a Telegram message). It is
// best effort: the watchdog logs an error and goes on with the other channels.
type Alert func(title, body string) error

// Watchdog is the Mac's out-of-band check of the server: every alert the VM raises comes
// from the VM itself, so a dead VM, a dead Baton or a dead tunnel says nothing. The Mac
// polls the server anyway; when no request has been answered for After, the watchdog tells
// the person on the Mac, once, reminds every Remind while it lasts, and says when the
// server is back. A server that answers with an error below 500 (a refused request) is
// there; network errors, timeouts and 5xx are silence (see Client.link).
//
// The Mac sleeping is not the server being silent: a tick that comes much later than Every
// (the process was suspended) restarts the count.
type Watchdog struct {
	DB *state.DB
	// After is how long the server may be silent (WatchdogMin).
	After time.Duration
	// Every is the tick; 0 = one minute. Remind repeats an unanswered alert; 0 = 6 hours.
	Every, Remind time.Duration
	// Paired reports whether this Mac has a device token; an unpaired Mac has no
	// server to watch. nil = always.
	Paired func() bool
	// Alerts are the channels, tried in order, all of them.
	Alerts []Alert
	Now    func() time.Time
	Logger *slog.Logger

	mu        sync.Mutex
	started   time.Time // the baseline while the link has never answered
	lastTick  time.Time
	silent    bool
	silentAt  time.Time
	lastAlert time.Time
}

func (w *Watchdog) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watchdog) every() time.Duration {
	if w.Every > 0 {
		return w.Every
	}
	return time.Minute
}

func (w *Watchdog) log() *slog.Logger {
	if w.Logger != nil {
		return w.Logger
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// Run checks every tick until ctx ends. After <= 0 turns the watchdog off.
func (w *Watchdog) Run(ctx context.Context) {
	if w.After <= 0 {
		return
	}
	t := time.NewTicker(w.every())
	defer t.Stop()
	for {
		w.Check()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Check is one tick: it alerts when the server has been silent for After (once), again
// after Remind, and when it answers again.
func (w *Watchdog) Check() {
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started.IsZero() {
		w.started = now
	}
	slept := !w.lastTick.IsZero() && now.Sub(w.lastTick) > 3*w.every()
	w.lastTick = now
	if slept {
		// The Mac was asleep: its link says nothing about the server for that time.
		w.started = now
		w.silent = false
		return
	}
	if w.Paired != nil && !w.Paired() {
		return
	}
	last := Link(w.DB).LastOK
	if last.Before(w.started) {
		last = w.started // never answered since this process started: count from the start
	}
	gap := now.Sub(last)
	switch {
	case gap <= w.After:
		if w.silent {
			w.silent = false
			w.send("Baton server answers again", fmt.Sprintf("The Baton server answers again after %s.", roundMinutes(now.Sub(w.silentAt))))
		}
	case !w.silent:
		w.silent, w.silentAt, w.lastAlert = true, last, now
		w.send("Baton server silent", w.silentText(gap))
	case now.Sub(w.lastAlert) >= w.remind():
		w.lastAlert = now
		w.send("Baton server still silent", w.silentText(gap))
	}
}

func (w *Watchdog) remind() time.Duration {
	if w.Remind > 0 {
		return w.Remind
	}
	return 6 * time.Hour
}

// silentText says what is known; the link error is a fixed phrase from Client.link, never a URL or a token.
func (w *Watchdog) silentText(gap time.Duration) string {
	msg := fmt.Sprintf("No answer from the Baton server for %s.", roundMinutes(gap))
	if e := Link(w.DB).Error; e != "" {
		msg += " Last problem: " + e + "."
	}
	return msg + " Work on the VM keeps running; check the VM, the tunnel and the Cloudflare Access token."
}

func (w *Watchdog) send(title, body string) {
	w.log().Warn("satellite watchdog", "alert", title)
	for _, a := range w.Alerts {
		if err := a(title, body); err != nil {
			w.log().Warn("satellite watchdog alert not delivered", "error", err)
		}
	}
}

func roundMinutes(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	if m < 1 {
		m = 1
	}
	if m == 1 {
		return "1 minute"
	}
	return fmt.Sprintf("%d minutes", m)
}
