package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/gitsync"
	"baton/internal/projects"
	"baton/internal/satellite"
)

func init() {
	register("home", "project homes: `status`, `move <project> [--create] [--yes]` (Mac to server), `adopt <owner/repo> [--yes]` (server: home an existing Forgejo repo without a Mac copy), `cancel [<repo>]` (server: list, or cancel, a home move a Mac left pending), `rekey <project> <owner/repo> [--yes]` (server), `upload <work-project> on|off`", cmdHome)
}

// homeMover builds the Mover for `baton home move`; tests replace it.
var homeMover = func(e *env) (*satellite.Mover, error) {
	if e.cfg.Role != config.RoleSatellite {
		return nil, fmt.Errorf("baton home move runs on the Mac in the satellite role (role = %q here)", e.cfg.Role)
	}
	creds, err := credentialStore(e.cfg)
	if err != nil {
		return nil, err
	}
	c := &satellite.Client{DB: e.db, Cfg: e.cfg, Creds: creds}
	return &satellite.Mover{DB: e.db, Server: c, Cfg: e.cfg}, nil
}

// homeAdopter builds the Repos for `baton home adopt`; tests replace it.
var homeAdopter = defaultHomeAdopter

func defaultHomeAdopter(e *env) (*gitsync.Repos, error) {
	if e.cfg.Role != config.RoleServer {
		return nil, fmt.Errorf("baton home adopt runs on the server (role = %q here)", e.cfg.Role)
	}
	creds, err := credentialStore(e.cfg)
	if err != nil {
		return nil, err
	}
	return &gitsync.Repos{Syncer: &gitsync.Syncer{DB: e.db, Cfg: e.cfg}, Forgejo: forgejoClient(e.cfg, creds, nil), WorkNames: macWorkNames(e.db, e.cfg)}, nil
}

// homeRekeyer builds the Rekeyer for `baton home rekey`; tests replace it.
var homeRekeyer = func(e *env) (*gitsync.Rekeyer, error) {
	if e.cfg.Role != config.RoleServer {
		return nil, fmt.Errorf("baton home rekey runs on the server (role = %q here)", e.cfg.Role)
	}
	creds, err := credentialStore(e.cfg)
	if err != nil {
		return nil, err
	}
	return &gitsync.Rekeyer{DB: e.db, Syncer: &gitsync.Syncer{DB: e.db, Cfg: e.cfg},
		Forgejo: forgejoClient(e.cfg, creds, nil), AdoptOwners: e.cfg.Server.ForgejoAdoptOwners, CreateOwner: e.cfg.Server.ForgejoOwner}, nil
}

func cmdHome(args []string, out io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: baton home status | move <project> [--create] [--yes] | adopt <owner/repo> [--yes] | cancel [<repo>] | rekey <project> <owner/repo> [--yes] | upload <project> on|off")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	switch args[0] {
	case "status":
		return homeStatus(e, out)
	case "move":
		var name string
		yes, create := false, false
		for _, a := range args[1:] {
			switch a {
			case "--yes", "-yes", "-y":
				yes = true
			case "--create", "-create":
				create = true
			default:
				name = a
			}
		}
		if name == "" {
			fmt.Fprintln(os.Stderr, "usage: baton home move <project> [--create] [--yes]")
			return 2
		}
		return homeMove(e, name, yes, create, out)
	case "adopt":
		var pos []string
		yes := false
		for _, a := range args[1:] {
			switch a {
			case "--yes", "-yes", "-y":
				yes = true
			default:
				pos = append(pos, a)
			}
		}
		if len(pos) != 1 {
			fmt.Fprintln(os.Stderr, "usage: baton home adopt <owner/repo> [--yes]")
			return 2
		}
		return homeAdopt(e, pos[0], yes, out)
	case "cancel":
		if len(args) > 2 {
			fmt.Fprintln(os.Stderr, "usage: baton home cancel [<owner/repo | repo | mac project>]")
			return 2
		}
		ref := ""
		if len(args) == 2 {
			ref = args[1]
		}
		return homeCancel(e, ref, out)
	case "rekey":
		var pos []string
		yes := false
		for _, a := range args[1:] {
			switch a {
			case "--yes", "-yes", "-y":
				yes = true
			default:
				pos = append(pos, a)
			}
		}
		if len(pos) != 2 {
			fmt.Fprintln(os.Stderr, "usage: baton home rekey <project-or-key> <owner/repo> [--yes]")
			return 2
		}
		return homeRekey(e, pos[0], pos[1], yes, out)
	case "upload":
		if len(args) != 3 || (args[2] != "on" && args[2] != "off") {
			fmt.Fprintln(os.Stderr, "usage: baton home upload <work-project> on|off")
			return 2
		}
		p, err := projects.Get(e.db, args[1])
		if err != nil {
			return fail(err)
		}
		if err := satellite.SetUpload(e.db, e.cfg, p, args[2] == "on"); err != nil {
			return fail(err)
		}
		if args[2] == "on" {
			fmt.Fprintf(out, "%s: metadata uploads on (items without paths or code, runs, gates)\n", p.Name)
		} else {
			fmt.Fprintf(out, "%s: uploads off, only totals leave this Mac\n", p.Name)
		}
		return 0
	}
	fmt.Fprintf(os.Stderr, "baton home: unknown subcommand %q\n", args[0])
	return 2
}

// refuseHomed refuses a local backlog write or run (CLI) for a project the
// satellite has moved to the server: the server is its single writer.
func (e *env) refuseHomed(projectID string) error {
	p, err := projects.Get(e.db, projectID)
	if err != nil {
		return err
	}
	return satellite.RefuseHomed(e.db, e.cfg.Role, p)
}

func homeStatus(e *env, out io.Writer) int {
	tracked := projects.TrackTracked
	list, err := projects.List(e.db, projects.Filter{Track: &tracked})
	if err != nil {
		return fail(err)
	}
	for _, p := range list {
		h, err := satellite.GetHome(e.db, p.ID)
		if err != nil {
			return fail(err)
		}
		line := fmt.Sprintf("%-28s %-8s home %-6s", p.Name, p.Profile, h.Home)
		if h.ForgejoRepo != "" {
			line += " repo " + h.ForgejoRepo
		}
		if e.cfg.Role == config.RoleServer && h.Home == satellite.HomeServer && h.DispatchHold {
			line += " agents held (allow them in the browser)"
		}
		if e.cfg.IsWork(p.Profile) {
			if h.Upload {
				line += " uploads on"
			} else {
				line += " uploads off"
			}
		}
		fmt.Fprintln(out, line)
	}
	return 0
}

func homeAdopt(e *env, repo string, yes bool, out io.Writer) int {
	r, err := homeAdopter(e)
	if err != nil {
		return fail(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	rep, err := r.Adopt(ctx, gitsync.AdoptRequest{Repo: repo, Apply: yes, Who: "cli"})
	fmt.Fprint(out, adoptLines(rep))
	if err != nil {
		return fail(err)
	}
	if !yes {
		fmt.Fprintln(out, "nothing done; run again with --yes to adopt")
		return 0
	}
	fmt.Fprintf(out, "%s is now homed on the server (project %s, base branch %s); its agents are held: allow them in the browser\n", rep.Key, rep.ProjectID, rep.Base)
	return 0
}

// homeCancel lists the pending home moves (no argument) or cancels one (server role). A pending move
// blocks adopting or moving the same repo for gitsync.PendingMoveTTL; cancelling it is audited and the Mac
// that was mid-move is told "no home move" on its next call. Nothing else is touched.
func homeCancel(e *env, ref string, out io.Writer) int {
	if e.cfg.Role != config.RoleServer {
		return fail(fmt.Errorf("baton home cancel runs on the server (role = %q here)", e.cfg.Role))
	}
	if ref == "" {
		moves, err := gitsync.ListPendingMoves(e.db, time.Now())
		if err != nil {
			return fail(err)
		}
		if len(moves) == 0 {
			fmt.Fprintln(out, "no pending home moves")
			return 0
		}
		for _, m := range moves {
			note := ""
			switch {
			case m.Cloning:
				note = ", the server is cloning it now (cannot be cancelled yet)"
			case m.Stale:
				note = ", stale: an adoption or a new move replaces it"
			}
			fmt.Fprintf(out, "%s  device %s, Mac project %s, base %s, started %s%s\n", m.Key, m.Device, m.LocalID, m.Base, m.Created.Format(time.RFC3339), note)
		}
		fmt.Fprintln(out, "cancel one with: baton home cancel <owner/repo>")
		return 0
	}
	m, err := gitsync.CancelMove(e.db, ref, "cli", time.Now())
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "cancelled the pending home move of %s (device %s); the Mac's project stays local, run the move again to retry\n", m.Key, m.Device)
	return 0
}

// adoptLines renders an adoption report for the CLI.
func adoptLines(rep gitsync.AdoptReport) string {
	var b strings.Builder
	if rep.Key != "" {
		fmt.Fprintf(&b, "adopt %s (base branch %s)\n", rep.Key, rep.Base)
	}
	for _, s := range rep.Steps {
		fmt.Fprintf(&b, "  %s\n", s)
	}
	for _, x := range rep.Refusals {
		fmt.Fprintf(&b, "  REFUSED: %s\n", x)
	}
	for _, x := range rep.Warnings {
		fmt.Fprintf(&b, "  WARNING: %s\n", x)
	}
	return b.String()
}

func homeRekey(e *env, project, target string, yes bool, out io.Writer) int {
	r, err := homeRekeyer(e)
	if err != nil {
		return fail(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	rep, err := r.Rekey(ctx, project, target, yes)
	if rep.OldKey != "" {
		fmt.Fprint(out, rep.Lines())
	}
	if err != nil {
		return fail(err)
	}
	if !yes {
		fmt.Fprintln(out, "nothing done; run again with --yes to rekey")
		return 0
	}
	fmt.Fprintf(out, "%s is now homed on %s; the Mac follows on its next poll (it re-points its forgejo remote)\n", rep.Name, rep.NewKey)
	return 0
}

func homeMove(e *env, name string, yes, create bool, out io.Writer) int {
	p, err := projects.Get(e.db, name)
	if err != nil {
		return fail(err)
	}
	m, err := homeMover(e)
	if err != nil {
		return fail(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	var opts []satellite.MoveOption
	if create {
		opts = append(opts, satellite.ForceCreate())
	}
	pv, err := m.Preview(ctx, p, opts...)
	if err != nil {
		return fail(err)
	}
	fmt.Fprint(out, pv.String())
	if len(pv.Refusals) > 0 {
		return fail(satellite.ErrMoveRefused)
	}
	if !yes {
		fmt.Fprintln(out, "nothing done; run again with --yes to move")
		return 0
	}
	_, res, err := m.Move(ctx, p, opts...)
	if err != nil {
		return fail(err)
	}
	printMoved(out, p.Name, res)
	return 0
}

// printMoved reports a finished move, with the server's warnings (for
// example: main is not protected on the new repo) after it.
func printMoved(out io.Writer, name string, res satellite.HomeCloneResponse) {
	fmt.Fprintf(out, "%s is now homed on the server as %s (server project %s); its backlog is written there\n", name, res.Key, res.ProjectID)
	for _, w := range res.Warnings {
		fmt.Fprintf(out, "WARNING: %s\n", w)
	}
}
