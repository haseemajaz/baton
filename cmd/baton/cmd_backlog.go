package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/projects"
	"baton/internal/retro"
)

func init() {
	register("list", "list backlog items [--decisions|--ready] [--project P] [--json]", cmdList)
	register("add", "add an item: baton add [--project P] [--decision] [--p N] [--tag t] [--owner agent|owner] [--size s|m|l] \"title\"", cmdAdd)
	register("move", "move an item: baton move <ID> <ready|doing|review|blocked|done> [--project P] [--note \"Key: text\"]", cmdMove)
	register("decide", "answer a decision: baton decide <ID> \"answer\" [--project P]", cmdDecide)
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, strings.TrimPrefix(v, "#")); return nil }

// splitFlags lets positional args appear before flags (Go's flag stops at the first positional).
func splitFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
	return pos, nil
}

func (e *env) deps() actions.Deps {
	v := brain.Open(e.cfg.VaultPath, e.cfg.BrainLockDir)
	brainHook := actions.BrainDecisionHook(v, func() string { return time.Now().Format("2006-01-02") })
	// Approving a retro proposal in the baton repo applies its diff first;
	// a failed apply leaves the decision open.
	return actions.Deps{DB: e.db, BeforeDecide: retro.BeforeDecide(e.retroDeps()), OnDecide: recordDecisionWrite(e.db, brainHook)}
}

func cmdList(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	decisions := fs.Bool("decisions", false, "only decisions waiting for the owner")
	ready := fs.Bool("ready", false, "only ready items")
	project := fs.String("project", "", "project name or id (default: cwd project, or all tracked)")
	all := fs.Bool("all", false, "all tracked projects even inside a project")
	asJSON := fs.Bool("json", false, "JSON output")
	if _, err := splitFlags(fs, args); err != nil {
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	var ps []projects.Project
	if p, perr := e.currentProject(*project); perr == nil && !*all {
		ps = []projects.Project{p}
	} else if *project != "" {
		return fail(perr)
	} else {
		t := projects.TrackTracked
		if ps, err = projects.List(e.db, projects.Filter{Track: &t}); err != nil {
			return fail(err)
		}
	}
	var st []backlog.Status
	if *decisions {
		st = append(st, backlog.NeedsDecision)
	}
	if *ready {
		st = append(st, backlog.Ready)
	}
	refs, errs := actions.List(ps, st...)
	for _, er := range errs {
		fmt.Fprintln(out, "warning:", er)
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(refs); err != nil {
			return fail(err)
		}
		return 0
	}
	for _, r := range refs {
		it := r.Item
		extra := ""
		if it.Owner != "" {
			extra += " @" + it.Owner
		}
		if it.Size != "" {
			extra += " size:" + it.Size
		}
		if it.Priority > 0 {
			extra += fmt.Sprintf(" p%d", it.Priority)
		}
		fmt.Fprintf(out, "%-28s %-6s %-15s %s%s\n", r.Project.Name, it.ID, it.Status.Title(), it.Title, extra)
	}
	return 0
}

func cmdAdd(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	project := fs.String("project", "", "project name or id")
	decision := fs.Bool("decision", false, "add a decision (Needs decision)")
	prio := fs.Int("p", 0, "priority 1-3")
	owner := fs.String("owner", "", "agent or owner (you)")
	size := fs.String("size", "", "s, m or l")
	var tags multi
	fs.Var(&tags, "tag", "tag (repeatable)")
	pos, err := splitFlags(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) == 0 {
		fmt.Fprintln(out, "usage: baton add [flags] \"title\"")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	p, err := e.currentProject(*project)
	if err != nil {
		return fail(err)
	}
	if err := e.refuseHomed(p.ID); err != nil {
		return fail(err)
	}
	who, err := backlog.NormalizeOwner(*owner, e.cfg.Owner())
	if err != nil {
		return fail(err)
	}
	it := backlog.Item{Title: strings.Join(pos, " "), Priority: *prio, Tags: tags, Owner: who, Size: *size, Status: backlog.Ready, Kind: backlog.KindTask}
	if *decision {
		it.Kind, it.Status = backlog.KindDecision, backlog.NeedsDecision
	}
	added, err := actions.Add(e.deps(), p, it)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "%s %s added to %s\n", added.ID, added.Title, p.Name)
	return 0
}

func cmdMove(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("move", flag.ContinueOnError)
	project := fs.String("project", "", "project name or id")
	note := fs.String("note", "", "note to set, \"Key: text\"")
	pos, err := splitFlags(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) != 2 {
		fmt.Fprintln(out, "usage: baton move <ID> <ready|doing|review|blocked|done>")
		return 2
	}
	to, err := actions.StatusFromWord(pos[1])
	if err != nil {
		return fail(err)
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	p, err := e.currentProject(*project)
	if err != nil {
		return fail(err)
	}
	if err := e.refuseHomed(p.ID); err != nil {
		return fail(err)
	}
	it, err := actions.Move(e.deps(), p, strings.ToUpper(pos[0]), to, *note, false)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "%s -> %s\n", it.ID, it.Status.Title())
	return 0
}

func cmdDecide(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("decide", flag.ContinueOnError)
	project := fs.String("project", "", "project name or id")
	pos, err := splitFlags(fs, args)
	if err != nil {
		return 2
	}
	if len(pos) < 2 {
		fmt.Fprintln(out, "usage: baton decide <ID> \"answer\"")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	p, err := e.currentProject(*project)
	if err != nil {
		return fail(err)
	}
	if err := e.refuseHomed(p.ID); err != nil {
		return fail(err)
	}
	it, err := actions.Decide(e.deps(), p, strings.ToUpper(pos[0]), strings.Join(pos[1:], " "))
	if err != nil && it.ID == "" {
		return fail(err)
	}
	if err != nil {
		fmt.Fprintln(out, "warning:", err)
	}
	fmt.Fprintf(out, "%s decided\n", it.ID)
	return 0
}
