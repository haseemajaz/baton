package main

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"

	"baton/internal/config"
	"baton/internal/demo"
	"baton/internal/projects"
)

func init() {
	register("demo", "create a sample project with a backlog and show it in the UI [--dir DIR] (default ~/baton-demo)", cmdDemo)
}

func cmdDemo(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	dir := fs.String("dir", filepath.Join(config.Home(), "baton-demo"), "folder for the sample project (must not exist, or be empty), outside your project roots")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(out, "usage: baton demo [--dir DIR]")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	// The demo is for trying Baton on one's own computer. On a server or a satellite it would put
	// a stray project into a shared registry.
	if e.cfg.Role != "" && e.cfg.Role != config.RoleLocal {
		return fail(fmt.Errorf("demo: only for the local role (role is %q)", e.cfg.Role))
	}
	res, err := demo.Prepare(e.db, e.cfg.Roots, *dir)
	if err != nil {
		return fail(err)
	}
	if res.Created {
		fmt.Fprintln(out, "created the sample project in", res.Dir)
	} else {
		fmt.Fprintln(out, "the sample project is already in", res.Dir)
	}
	switch {
	case res.Existing == nil:
		fmt.Fprintf(out, "registered as %q (tracked). Open the board: http://127.0.0.1:%d (start it with `baton serve`)\n", demo.Name, e.cfg.Port)
	case res.Existing.Track == projects.TrackIgnored:
		fmt.Fprintf(out, "%q is registered but ignored: run `baton track %s` to show it again\n", demo.Name, demo.Name)
	default:
		fmt.Fprintf(out, "%q is already registered, left as it was. Open the board: http://127.0.0.1:%d\n", demo.Name, e.cfg.Port)
	}
	fmt.Fprintln(out, "The demo starts no agent run. Remove it any time: delete the folder and run `baton ignore baton-demo`.")
	return 0
}
