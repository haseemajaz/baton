package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"baton/internal/brain"
	"baton/internal/dispatch"
	"baton/internal/review"
)

func init() {
	register("review", "show an agent run for review: baton review <project> <ID> [--diff]", cmdReview)
	register("merge", "merge a reviewed agent branch locally (never pushes): baton merge <project> <ID> [--ungated <sha>]", cmdMerge)
	register("discard", "discard an agent branch, item -> Blocked: baton discard <project> <ID> [--reason \"...\"]", cmdDiscard)
	register("sendback", "send an agent run back with feedback: baton sendback <project> <ID> \"feedback\"", cmdSendBack)
}

func (e *env) reviewDeps() review.Deps {
	return review.Deps{DB: e.db, Cfg: e.cfg, Vault: brain.Open(e.cfg.VaultPath, e.cfg.BrainLockDir)}
}

// reviewArgs parses `<project> <ID> [extra...]` with flags anywhere.
func reviewArgs(name string, args []string, fs *flag.FlagSet, extra int) (*env, string, string, []string, int) {
	pos, err := splitFlags(fs, args)
	if err != nil {
		return nil, "", "", nil, 2
	}
	if len(pos) < 2 || len(pos) > 2+extra {
		fmt.Fprintf(os.Stderr, "usage: %s\n", commands[name].help)
		return nil, "", "", nil, 2
	}
	e, err := openEnv()
	if err != nil {
		return nil, "", "", nil, fail(err)
	}
	p, err := e.currentProject(pos[0])
	if err != nil {
		e.close()
		return nil, "", "", nil, fail(err)
	}
	return e, p.ID, pos[1], pos[2:], -1
}

func cmdReview(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	showDiff := fs.Bool("diff", false, "print the unified diff")
	e, pid, id, _, code := reviewArgs("review", args, fs, 0)
	if code >= 0 {
		return code
	}
	defer e.close()
	d, err := review.Get(context.Background(), e.db, pid, id, 0)
	if err != nil {
		return fail(err)
	}
	r := d.Run
	fmt.Fprintf(out, "%s %s run %s: %s\n", r.ItemID, r.Branch, r.ID, r.State)
	fmt.Fprintf(out, "tool %s %s, $%.2f of $%.2f, base %s\n", r.Tool, r.Model, r.USD, r.CapUSD, r.BaseBranch)
	if r.Reason != "" {
		fmt.Fprintf(out, "reason: %s\n", r.Reason)
	}
	if r.Summary != "" {
		fmt.Fprintf(out, "\nsummary:\n%s\n", r.Summary)
	}
	if r.Gates != "" {
		fmt.Fprintf(out, "\ngates:\n%s\n", r.Gates)
	}
	switch {
	case r.GatedSHA != "":
		fmt.Fprintf(out, "gated commit: %s (only it is merged)\n", r.GatedSHA)
	case r.State == dispatch.StateReview && d.Tip != "":
		fmt.Fprintf(out, "ungated: gated before T-69; re-run the gate, or merge this commit with: baton merge <project> %s --ungated %s\n", r.ItemID, d.Tip)
	}
	fmt.Fprintf(out, "\nfiles (%d):\n", len(d.Files))
	for _, f := range d.Files {
		fmt.Fprintf(out, "  +%-5d -%-5d %s\n", f.Added, f.Deleted, f.Path)
	}
	if *showDiff {
		fmt.Fprintf(out, "\n%s", d.Diff)
		if d.Truncated {
			fmt.Fprintln(out, "\n[diff truncated]")
		}
	}
	return 0
}

func cmdMerge(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("merge", flag.ContinueOnError)
	ungated := fs.String("ungated", "", "merge this commit of a run gated before T-69 (no gated commit recorded); the full sha from baton review")
	e, pid, id, _, code := reviewArgs("merge", args, fs, 0)
	if code >= 0 {
		return code
	}
	defer e.close()
	if err := e.refuseHomed(pid); err != nil {
		return fail(err)
	}
	d := e.reviewDeps()
	d.Ungated = strings.TrimSpace(*ungated) // only the commit that is the branch's tip; Merge checks it
	return reviewResult(out, review.Merge(context.Background(), d, pid, id), "merged "+id+" (local merge commit, nothing pushed)")
}

func cmdDiscard(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("discard", flag.ContinueOnError)
	reason := fs.String("reason", "", "why the run is discarded (goes into the Blocked note)")
	e, pid, id, _, code := reviewArgs("discard", args, fs, 0)
	if code >= 0 {
		return code
	}
	defer e.close()
	if err := e.refuseHomed(pid); err != nil {
		return fail(err)
	}
	return reviewResult(out, review.Discard(context.Background(), e.reviewDeps(), pid, id, *reason), "discarded "+id+"; item is Blocked")
}

func cmdSendBack(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("sendback", flag.ContinueOnError)
	e, pid, id, rest, code := reviewArgs("sendback", args, fs, 1)
	if code >= 0 {
		return code
	}
	defer e.close()
	if err := e.refuseHomed(pid); err != nil {
		return fail(err)
	}
	feedback := strings.Join(rest, " ")
	return reviewResult(out, review.SendBack(context.Background(), e.reviewDeps(), pid, id, feedback), "sent back "+id+"; the next run continues on its branch")
}

// reviewResult prints ok, or a follow-up warning (still exit 0), or fails.
func reviewResult(out io.Writer, err error, ok string) int {
	switch {
	case err == nil:
		fmt.Fprintln(out, ok)
		return 0
	case errors.Is(err, review.ErrFollowUp):
		fmt.Fprintln(out, ok)
		fmt.Fprintln(os.Stderr, "baton: warning:", err)
		return 0
	}
	return fail(err)
}
