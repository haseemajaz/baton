package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"

	"baton/internal/notify"
	"baton/internal/routines"
)

func init() {
	register("routines", "plan routine start times: baton routines spread [--yes <digest>] (preview; --yes applies that preview)", cmdRoutines)
}

// routinesAlert is where the CLI sends the alert the browser sends after a spread (a test replaces it).
var routinesAlert = func(e *env) notify.Sender { return alertSender(e, slog.Default()) }

// Spread alert, the same text the browser's Spread start times button sends.
const (
	spreadAlertTitle = "Routines re-timed"
	spreadAlertBody  = "%d plan routine(s) moved to spread start times"
)

// cmdRoutines is `baton routines spread`: it previews which plan routines start at the same time as
// another and where each would move (T-72), with the preview's digest; `--yes <digest>` applies
// exactly that preview and refuses when the routines changed since. Only start times change, every
// move is audited, and Telegram gets the alert the browser sends. Shell access to the server is
// The owner's, like `baton breaker reset`.
func cmdRoutines(args []string, out io.Writer) int {
	digest := ""
	switch {
	case len(args) == 1 && args[0] == "spread":
	case len(args) == 3 && args[0] == "spread" && args[1] == "--yes" && args[2] != "":
		digest = args[2]
	default:
		fmt.Fprintln(os.Stderr, "usage: baton routines spread [--yes <digest>]")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	svc := &routines.Service{DB: e.db, Cfg: e.cfg}
	pv, err := svc.SpreadPreview()
	if err != nil {
		return fail(err)
	}
	if len(pv.Changes) == 0 {
		fmt.Fprintln(out, "no plan routines share a start time: nothing to spread")
		return 0
	}
	for _, c := range pv.Changes {
		paused := ""
		if c.Paused {
			paused = " (paused)"
		}
		fmt.Fprintf(out, "routine %d %q: %s -> %s, %s%s\n", c.RoutineID, c.Name, c.From, c.To, c.Describe, paused)
	}
	if digest == "" {
		fmt.Fprintf(out, "%d routine(s) would move; to apply exactly this: baton routines spread --yes %s\n", len(pv.Changes), pv.Digest)
		return 0
	}
	n, err := svc.SpreadApply("the baton CLI", digest)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "moved %d routine(s)\n", n)
	if n > 0 {
		if err := routinesAlert(e).Send(spreadAlertTitle, fmt.Sprintf(spreadAlertBody, n)); err != nil {
			fmt.Fprintln(os.Stderr, "baton routines: alert not sent:", err)
		}
	}
	return 0
}
