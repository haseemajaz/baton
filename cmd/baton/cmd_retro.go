package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"baton/internal/actions"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/retro"
	"baton/internal/usage"
)

func init() {
	register("retro", "weekly retrospective: metrics, proposals, report [--dry-run] [--no-agent]", cmdRetro)
	register("apply", "approve and apply a retro proposal of baton's backlog: baton apply <D-ID>", cmdApply)
	register("revert", "undo one applied change: baton revert <applyID>", cmdRevert)
	register("followups", "check applied proposals after 14 days, propose reverts when worse", cmdFollowups)
}

// retroDeps wires the retro to the real git, claude, vault and price table.
func (e *env) retroDeps() retro.Deps {
	prices, err := usage.LoadPrices(config.PricesPath())
	if err != nil {
		fmt.Fprintln(os.Stderr, "baton: prices:", err, "(using built-in prices)")
		prices = usage.SeedPrices()
	}
	return retro.Deps{
		DB: e.db, Cfg: e.cfg, Vault: brain.Open(e.cfg.VaultPath, e.cfg.BrainLockDir),
		Agent: retroAgent(e.cfg), Git: retro.DefaultGit, Now: time.Now, Prices: prices,
	}
}

// retroAgent is the retro's claude: on the user's own login, except in the
// server role, where user baton has none and the claude-token credential is
// handed over (in the environment only), as the orchestrator's agent gets it.
func retroAgent(cfg config.Config) func(context.Context, string, string) (string, error) {
	if cfg.Role != config.RoleServer {
		return retro.DefaultAgent
	}
	creds := credentials.Default(cfg)
	return retro.NewAgent(func() (string, error) { return creds.Get(retro.ClaudeCredential) })
}

func cmdRetro(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("retro", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "ask the agent but write nothing; print the report")
	noAgent := fs.Bool("no-agent", false, "metrics and report only")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	ctx := context.Background()
	if _, err := ingest(ctx, e); err != nil {
		fmt.Fprintln(out, "warning: ingest:", err)
	}
	r, err := retro.Run(ctx, e.retroDeps(), retro.Options{DryRun: *dry, NoAgent: *noAgent})
	if err != nil && r.Markdown == "" {
		return fail(err)
	}
	if *dry || r.Path == "" {
		fmt.Fprint(out, r.Markdown)
	} else {
		fmt.Fprintln(out, "report:", r.Path)
		for _, a := range r.Added {
			fmt.Fprintf(out, "%s %s\n", a.ID, a.Title)
		}
		for _, s := range r.Skipped {
			fmt.Fprintln(out, "skipped:", s)
		}
	}
	if r.BrainErr != nil {
		fmt.Fprintln(out, "warning: brain:", r.BrainErr)
	}
	recordRetroWrites(e.db, e.cfg.VaultPath, r)
	if err != nil {
		return fail(err)
	}
	return 0
}

// cmdApply answers the baton decision with "(a) apply": the retro hook
// applies the diff first (a failed apply leaves the decision open), then the
// decision and the brain entry are written, exactly like an approval in the UI.
func cmdApply(args []string, out io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(out, "usage: baton apply <D-ID>")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	rd := e.retroDeps()
	today := func() string { return time.Now().Format(time.DateOnly) }
	ad := actions.Deps{DB: e.db, BeforeDecide: retro.BeforeDecide(rd), OnDecide: actions.BrainDecisionHook(rd.Vault, today)}
	id := strings.ToUpper(strings.TrimSpace(args[0]))
	it, err := actions.Decide(ad, retro.BatonProject(rd), id, "(a) apply")
	if err != nil && it.ID == "" {
		if errors.Is(err, actions.ErrNotDecided) {
			fmt.Fprintln(out, "not applied; the decision stays open:", err)
			return 1
		}
		return fail(err)
	}
	if err != nil {
		fmt.Fprintln(out, "applied and decided, but the brain entry failed:", err)
	}
	rows, qerr := e.db.Query(`SELECT id, kind, target, backup_path, commit_sha FROM applies WHERE item_ref = ? AND reverted_at = 0 ORDER BY id`, it.ID)
	if qerr != nil {
		return fail(qerr)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var a retro.Applied
		if err := rows.Scan(&a.ID, &a.Kind, &a.Target, &a.BackupPath, &a.CommitSHA); err != nil {
			return fail(err)
		}
		extra := a.CommitSHA
		if a.BackupPath != "" {
			extra = "backup " + a.BackupPath
		}
		fmt.Fprintf(out, "apply %d: %s %s %s\n", a.ID, a.Kind, a.Target, extra)
	}
	fmt.Fprintf(out, "%s applied; undo with `baton revert <apply>`\n", it.ID)
	return 0
}

func cmdRevert(args []string, out io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(out, "usage: baton revert <applyID>")
		return 2
	}
	id, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil {
		fmt.Fprintln(out, "usage: baton revert <applyID> (a number, see `baton apply` output)")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	if err := retro.Revert(context.Background(), e.retroDeps(), id); err != nil {
		if errors.Is(err, retro.ErrChangedSince) {
			fmt.Fprintln(out, "not reverted: the file changed after the apply. Compare it with the backup (applies.backup_path) and restore by hand.")
		}
		return fail(err)
	}
	fmt.Fprintf(out, "apply %d reverted\n", id)
	return 0
}

func cmdFollowups(args []string, out io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(out, "usage: baton followups")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	fs, err := retro.Followups(context.Background(), e.retroDeps())
	if err != nil {
		return fail(err)
	}
	if len(fs) == 0 {
		fmt.Fprintln(out, "no follow-ups due")
	}
	for _, f := range fs {
		verdict := "ok"
		if f.Worse {
			verdict = "worse, proposed " + f.RevertDecision
		}
		fmt.Fprintf(out, "%s %s %.4g -> %.4g: %s\n", f.ItemID, f.Metric, f.Baseline, f.Now, verdict)
	}
	return 0
}
