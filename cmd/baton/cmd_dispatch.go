package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"baton/internal/alerts"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/dispatch"
	"baton/internal/satellite"
	"baton/internal/settings"
)

func init() {
	register("dispatch", "agent dispatcher: baton dispatch status [--json] | pause | resume | tick", cmdDispatch)
	register("run", "run one backlog item with an agent now (also #prod/#security): baton run <project> <ID> [--retry: a Blocked item, back to Ready first]", cmdRun)
}

func (e *env) dispatcher() *dispatch.Dispatcher {
	d := &dispatch.Dispatcher{DB: e.db, Cfg: e.cfg, Vault: brain.Open(e.cfg.VaultPath, e.cfg.BrainLockDir), Resources: dispatch.ResourcesFor(e.cfg)}
	if e.cfg.Role == config.RoleServer || e.cfg.Role == config.RoleSatellite {
		d.External = satellite.External(e.db) // one daily pool across the VM and the Mac
		d.ExternalMonth = satellite.ExternalMonth(e.db)
	}
	if e.cfg.Role == config.RoleServer {
		wireRemote(e.cfg, d, credentials.Default(e.cfg)) // agents only as baton-agent, via the runner
	}
	dispatchHomes(e, d)
	al := alerts.Service{DB: e.db, Send: alertSender(e, slog.Default())}
	d.Report = func(name, msg string) { _ = al.Report(name, msg) }
	d.Resolve = func(name, msg string) { _, _ = al.Resolve(name, msg) }
	return d
}

func cmdDispatch(args []string, out io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: baton dispatch status [--json] | pause | resume | tick")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	switch args[0] {
	case "status":
		st, err := e.dispatcher().Status(time.Now())
		if err != nil {
			return fail(err)
		}
		if len(args) > 1 && args[1] == "--json" {
			enc := json.NewEncoder(out)
			enc.SetIndent("", "  ")
			if err := enc.Encode(st); err != nil {
				return fail(err)
			}
			return 0
		}
		printDispatchStatus(out, st)
		return 0
	case "pause", "resume":
		if err := settings.SetDispatchPaused(e.db, args[0] == "pause"); err != nil {
			return fail(err)
		}
		_ = settings.Set(e.db, settings.KeyTelegramPaused, "false") // a pause or resume by hand is not Telegram's
		fmt.Fprintf(out, "dispatcher %sd\n", args[0])
		return 0
	case "tick":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		d := e.dispatcher()
		started, err := d.Tick(ctx)
		if err != nil {
			fmt.Fprintln(os.Stderr, "baton:", err)
		}
		if len(started) == 0 {
			st, _ := d.Status(time.Now())
			fmt.Fprintf(out, "nothing started%s\n", reasonSuffix(st.Reason))
			return exitFor(err)
		}
		for _, r := range started {
			fmt.Fprintf(out, "started %s %s %s on %s (waiting for it to finish)\n", r.ID, r.ItemID, r.Tool, r.Branch)
		}
		d.Wait()
		for _, r := range started {
			printRunOutcome(e, out, r)
		}
		return exitFor(err)
	}
	fmt.Fprintf(os.Stderr, "baton dispatch: unknown subcommand %q\n", args[0])
	return 2
}

func cmdRun(args []string, out io.Writer) int {
	retry := false
	if len(args) == 3 && args[2] == "--retry" {
		retry, args = true, args[:2]
	}
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: baton run <project> <ID> [--retry]")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	p, err := e.currentProject(args[0])
	if err != nil {
		return fail(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	d := e.dispatcher()
	run := d.RunNow
	if retry {
		run = d.Retry
	}
	r, err := run(ctx, p.ID, args[1])
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "started %s %s %s on %s in %s (Ctrl-C interrupts it)\n", r.ID, r.ItemID, r.Tool, r.Branch, r.Worktree)
	d.Wait()
	return printRunOutcome(e, out, r)
}

func printRunOutcome(e *env, out io.Writer, r dispatch.Run) int {
	got, err := dispatch.GetRun(e.db, r.ProjectID, r.ItemID)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "%s %s: %s $%.2f", got.ID, got.ItemID, got.State, got.USD)
	if got.Reason != "" {
		fmt.Fprintf(out, " (%s)", got.Reason)
	}
	fmt.Fprintln(out)
	if got.State != dispatch.StateReview {
		return 1
	}
	return 0
}

func printDispatchStatus(out io.Writer, st dispatch.Status) {
	state := "running"
	if st.Reason != "" {
		state = st.Reason
	}
	fmt.Fprintf(out, "dispatcher: %s\n", state)
	fmt.Fprintf(out, "today: $%.2f of $%.2f, codex runs %d of %d\n", st.SpentUSD, st.BudgetUSD, st.CodexRuns, st.CodexLimit)
	if st.MonthBudgetUSD > 0 {
		fmt.Fprintf(out, "month: $%.2f of $%.2f\n", st.MonthSpentUSD, st.MonthBudgetUSD)
	}
	for _, w := range st.PlanWaits {
		fmt.Fprintf(out, "plan limit: %s\n", w.Text())
	}
	fmt.Fprintf(out, "running: %d\n", len(st.Running))
	for _, r := range st.Running {
		fmt.Fprintf(out, "  %s %s %s %s since %s (cap $%.2f)\n", r.ID, r.ItemID, r.Tool, r.Branch, r.Started.Format("15:04"), r.CapUSD)
	}
	fmt.Fprintf(out, "queue: %d\n", len(st.Queue))
	for _, c := range st.Queue {
		fmt.Fprintf(out, "  %-20s %-6s size:%s %s %s\n", c.Project, c.ItemID, c.Size, c.Tool, c.Title)
	}
}

func reasonSuffix(r string) string {
	if r == "" {
		return ""
	}
	return " (" + r + ")"
}

func exitFor(err error) int {
	if err != nil {
		return 1
	}
	return 0
}
