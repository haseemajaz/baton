package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/projects"
)

func init() {
	register("scan", "discover projects under the configured roots", cmdScan)
	register("projects", "list projects [--new|--tracked|--ignored] [--json]", cmdProjects)
	register("track", "track a project: baton track <name|id> | --all-git", cmdTrack(projects.TrackTracked))
	register("profile", "change a project's profile: baton profile <name|id> <profile> [--yes]", cmdProfile)
	register("ignore", "ignore a project: baton ignore <name|id>", cmdTrack(projects.TrackIgnored))
}

func scan(e *env) (int, error) {
	found, err := projects.Discover(e.cfg)
	if err != nil {
		return 0, err
	}
	added, kept, err := projects.SyncGuarded(e.db, found, e.cfg.IsWork)
	for _, k := range kept {
		// A work project is never turned into a non-work one by a scan; baton profile does that on purpose.
		slog.Warn("a work project's profile was kept although its root says otherwise", "project", k.Name, "kept", k.Stored, "root says", k.Found)
	}
	return added, err
}

func cmdScan(args []string, out io.Writer) int {
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	added, err := scan(e)
	if err != nil {
		return fail(err)
	}
	all, err := projects.List(e.db, projects.Filter{})
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "%d projects known, %d new\n", len(all), added)
	return 0
}

func cmdProjects(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("projects", flag.ContinueOnError)
	onlyNew := fs.Bool("new", false, "only new (untracked, not ignored)")
	tracked := fs.Bool("tracked", false, "only tracked")
	ignored := fs.Bool("ignored", false, "only ignored")
	asJSON := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	var f projects.Filter
	pick := func(v int) { f.Track = &v }
	switch {
	case *onlyNew:
		pick(projects.TrackNew)
	case *tracked:
		pick(projects.TrackTracked)
	case *ignored:
		pick(projects.TrackIgnored)
	}
	list, err := projects.List(e.db, f)
	if err != nil {
		return fail(err)
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(list); err != nil {
			return fail(err)
		}
		return 0
	}
	state := map[int]string{projects.TrackNew: "new", projects.TrackTracked: "tracked", projects.TrackIgnored: "ignored"}
	for _, p := range list {
		flags := []string{}
		if !p.Git {
			flags = append(flags, "no-git")
		}
		if p.Remote {
			flags = append(flags, "remote")
		}
		fmt.Fprintf(out, "%-10s %-8s %-8s %-45s %s\n", p.ID, p.Profile, state[p.Track], p.Name, strings.Join(flags, ","))
	}
	return 0
}

func cmdTrack(track int) func([]string, io.Writer) int {
	return func(args []string, out io.Writer) int {
		fs := flag.NewFlagSet("track", flag.ContinueOnError)
		allGit := fs.Bool("all-git", false, "track every new project that is a git repo")
		if err := fs.Parse(args); err != nil {
			return 2
		}
		e, err := openEnv()
		if err != nil {
			return fail(err)
		}
		defer e.close()
		var targets []projects.Project
		if *allGit && track == projects.TrackTracked {
			n := projects.TrackNew
			list, err := projects.List(e.db, projects.Filter{Track: &n})
			if err != nil {
				return fail(err)
			}
			for _, p := range list {
				if p.Git {
					targets = append(targets, p)
				}
			}
		} else {
			if fs.NArg() != 1 {
				fmt.Fprintln(out, "usage: baton track|ignore <name|id>")
				return 2
			}
			p, err := projects.Get(e.db, fs.Arg(0))
			if err != nil {
				return fail(err)
			}
			targets = append(targets, p)
		}
		for _, p := range targets {
			if err := projects.SetTrack(e.db, p.ID, track); err != nil {
				return fail(err)
			}
			fmt.Fprintf(out, "%s %s\n", map[int]string{1: "tracked", 2: "ignored"}[track], p.Name)
		}
		return 0
	}
}

// cmdProfile changes a project's profile. A scan never turns a work project into a non-work one (a wrong
// root would un-hide it), so this is the deliberate way; without --yes it only says what would change.
func cmdProfile(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("profile", flag.ContinueOnError)
	yes := fs.Bool("yes", false, "do it (without it: show what would change)")
	// flags may follow the positional arguments
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return 2
		}
		args = fs.Args()
		if len(args) > 0 {
			pos, args = append(pos, args[0]), args[1:]
		}
	}
	if len(pos) != 2 {
		fmt.Fprintln(os.Stderr, "usage: baton profile <name|id> <profile> [--yes]")
		return 2
	}
	profile := strings.TrimSpace(pos[1])
	if !config.HandleRe.MatchString(profile) {
		return fail(fmt.Errorf("profile %q: lower-case letters, digits, - and _, starting with a letter", profile))
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	p, err := projects.Get(e.db, pos[0])
	if err != nil {
		return fail(err)
	}
	if p.Profile == profile {
		fmt.Fprintf(out, "%s already has the profile %s\n", p.Name, profile)
		return 0
	}
	effect := ""
	if e.cfg.IsWork(p.Profile) && !e.cfg.IsWork(profile) {
		effect = " It stops being a work project: Telegram, the autopilot, routine messages, the agents' brain tools and the satellite's redaction treat it as an ordinary one from now on."
	}
	if !*yes {
		fmt.Fprintf(out, "would change %s from profile %s to %s.%s\nRun again with --yes to do it.\n", p.Name, p.Profile, profile, effect)
		return 0
	}
	if err := projects.SetProfile(e.db, p.ID, profile); err != nil {
		return fail(err)
	}
	_ = events.Record(e.db, "profile", p.ID, fmt.Sprintf("profile %s -> %s", p.Profile, profile))
	fmt.Fprintf(out, "%s: profile %s -> %s.%s\n", p.Name, p.Profile, profile, effect)
	return 0
}
