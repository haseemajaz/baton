package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"sort"
	"strconv"
	"time"

	"baton/internal/audit"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/state"
	"baton/internal/web"
)

func init() {
	register("audit", "check projects against the standards [--project X | --all] [--dry-run]", cmdAudit)
	register("proposals", "list open audit proposals [--project X]", cmdProposals)
	register("accept", "accept an audit proposal into the project's backlog <id>", cmdAccept)
	register("dismiss", "dismiss an audit proposal <id>", cmdDismiss)

	onMissing = func(db *state.DB, p projects.Project, tool string) {
		_ = audit.Propose(db, p.ID, audit.FP("missing-tool", tool), "T",
			"Install "+tool+" so its check runs",
			"Context: the quality gate skipped "+tool+" because it is not installed.", 3, "tooling")
	}
	auditStore = func(e *env) web.AuditStore { return auditAdapter{e.db} }
}

type auditAdapter struct{ db *state.DB }

func (a auditAdapter) ListOpen(projectID string) ([]web.Proposal, error) {
	ps, err := audit.ListOpen(a.db, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]web.Proposal, 0, len(ps))
	for _, p := range ps {
		out = append(out, web.Proposal{ID: p.ID, ProjectID: p.ProjectID, Check: checkName(p), Kind: p.Kind,
			Title: p.Title, Body: p.Body, Priority: p.Priority, Created: p.Created})
	}
	return out, nil
}

func (a auditAdapter) Accept(id int64) (string, error) { return audit.Accept(a.db, id) }
func (a auditAdapter) Dismiss(id int64) error          { return audit.Dismiss(a.db, id) }

// checkName is the first tag of a proposal, which the audit sets to the check name.
func checkName(p audit.Proposal) string {
	if len(p.Tags) > 0 {
		return p.Tags[0]
	}
	return "audit"
}

func cmdAudit(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	name := fs.String("project", "", "project name or id (default: the one containing the working directory)")
	all := fs.Bool("all", false, "every tracked project")
	dry := fs.Bool("dry-run", false, "print findings without saving proposals")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	var list []projects.Project
	if *all {
		t := projects.TrackTracked
		if list, err = projects.List(e.db, projects.Filter{Track: &t}); err != nil {
			return fail(err)
		}
	} else {
		p, err := e.currentProject(*name)
		if err != nil {
			return fail(err)
		}
		list = []projects.Project{p}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	total, added := 0, 0
	for _, p := range list {
		ps := audit.CheckContext(ctx, p, e.cfg.Audit.Identity)
		total += len(ps)
		if *dry {
			for _, pr := range ps {
				fmt.Fprintf(out, "%s\t%s\t%s\n", p.Name, pr.FP, pr.Title)
			}
			continue
		}
		n, err := audit.Save(e.db, ps)
		if err != nil {
			return fail(err)
		}
		added += n
		if n > 0 {
			_ = events.Record(e.db, "backlog", p.ID, fmt.Sprintf("audit: %d new proposals", n))
		}
	}
	if *dry {
		fmt.Fprintf(out, "%d findings in %d projects (dry run, nothing saved)\n", total, len(list))
	} else {
		fmt.Fprintf(out, "%d findings in %d projects, %d new proposals; review with `baton proposals`\n", total, len(list), added)
	}
	return 0
}

func cmdProposals(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("proposals", flag.ContinueOnError)
	name := fs.String("project", "", "project name or id")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	pid := ""
	if *name != "" {
		p, err := projects.Get(e.db, *name)
		if err != nil {
			return fail(err)
		}
		pid = p.ID
	}
	ps, err := audit.ListOpen(e.db, pid)
	if err != nil {
		return fail(err)
	}
	names := projectNames(e)
	sort.SliceStable(ps, func(i, j int) bool { return names(ps[i].ProjectID) < names(ps[j].ProjectID) })
	for _, p := range ps {
		fmt.Fprintf(out, "%d\t%s\tp%d\t%s\n", p.ID, names(p.ProjectID), p.Priority, p.Title)
	}
	fmt.Fprintf(out, "%d open\n", len(ps))
	return 0
}

func proposalID(args []string) (int64, error) {
	if len(args) != 1 {
		return 0, fmt.Errorf("usage: baton accept|dismiss <proposal id>")
	}
	return strconv.ParseInt(args[0], 10, 64)
}

func cmdAccept(args []string, out io.Writer) int {
	id, err := proposalID(args)
	if err != nil {
		return fail(err)
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	item, err := audit.Accept(e.db, id)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "accepted as %s\n", item)
	return 0
}

func cmdDismiss(args []string, out io.Writer) int {
	id, err := proposalID(args)
	if err != nil {
		return fail(err)
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	if err := audit.Dismiss(e.db, id); err != nil {
		return fail(err)
	}
	fmt.Fprintln(out, "dismissed")
	return 0
}
