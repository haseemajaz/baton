package main

import (
	"fmt"
	"io"
	"os"
	"time"

	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/settings"
)

func init() {
	register("drain", "stop new agent runs for a deploy: baton drain on | off | status (status prints drain=on|off running=N)", cmdDrain)
	register("breaker", "failure circuit breaker: baton breaker status | reset", cmdBreaker)
}

// cmdDrain turns the drain on or off (setting `drain`, read by the dispatcher, routines, the autopilot
// and Telegram /run) and reports it with the number of runs still going. deploy/deploy.sh uses it:
// `drain on`, poll `drain status` until running=0, deploy, `drain off`.
func cmdDrain(args []string, out io.Writer) int {
	if len(args) != 1 || (args[0] != "on" && args[0] != "off" && args[0] != "status") {
		fmt.Fprintln(os.Stderr, "usage: baton drain on | off | status")
		return 2
	}
	// No migration here: deploy.sh runs this with the new binary before it copies the database, and the
	// old Baton is still serving it.
	e, err := openEnvNoMigrate()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	switch args[0] {
	case "on", "off":
		on := args[0] == "on"
		was := settings.Bool(e.db, settings.KeyDrain, false)
		if err := settings.Set(e.db, settings.KeyDrain, fmt.Sprint(on)); err != nil {
			return fail(err)
		}
		if was != on {
			_ = events.Record(e.db, "drain", "", "drain "+args[0]+" (baton drain)")
		}
	}
	var running int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM runs WHERE state = ?`, dispatch.StateRunning).Scan(&running); err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "drain=%s running=%d\n", onOff(settings.Bool(e.db, settings.KeyDrain, false)), running)
	return 0
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// cmdBreaker shows the circuit breaker (the global trip and the projects it skips) and resets it.
func cmdBreaker(args []string, out io.Writer) int {
	if len(args) != 1 || (args[0] != "status" && args[0] != "reset") {
		fmt.Fprintln(os.Stderr, "usage: baton breaker status | reset")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	d := e.dispatcher()
	if args[0] == "reset" {
		if d.ResetBreaker("the baton CLI") {
			fmt.Fprintln(out, "circuit breaker reset: agents start again")
		} else {
			fmt.Fprintln(out, "circuit breaker was not tripped")
		}
		return 0
	}
	g := d.BreakerService().State()
	if g.Tripped {
		fmt.Fprintf(out, "circuit breaker: TRIPPED since %s: %s (next probe %s)\n",
			time.Unix(g.At, 0).Format("2006-01-02 15:04"), g.Reason, time.Unix(g.NextProbe, 0).Format("15:04"))
	} else {
		fmt.Fprintln(out, "circuit breaker: ok")
	}
	for _, sk := range d.BreakerService().Skipped() {
		fmt.Fprintf(out, "skipped: %s\n", d.ProjectLabel(sk.ProjectID)+": "+sk.Text())
	}
	return 0
}
