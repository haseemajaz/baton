package main

import (
	"fmt"
	"io"

	"baton/internal/brain"
	"baton/internal/projects"
)

func init() {
	register("brain", "brain link <project> [note] | brain status <project> | brain autolink", cmdBrain)
}

// autoLink links projects without a note when exactly one candidate matches.
func autoLink(e *env) (int, error) {
	v := brain.Open(e.cfg.VaultPath, e.cfg.BrainLockDir)
	notes, err := v.ProjectNotes()
	if err != nil {
		return 0, err
	}
	list, err := projects.List(e.db, projects.Filter{})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range list {
		if p.BrainNote != "" || p.Track == projects.TrackIgnored {
			continue
		}
		if m := brain.Match(lastElem(p.Name), notes); len(m) == 1 {
			if err := projects.SetBrainNote(e.db, p.ID, m[0]); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

func lastElem(name string) string {
	for i := len(name) - 1; i >= 0; i-- {
		if name[i] == '/' {
			return name[i+1:]
		}
	}
	return name
}

func cmdBrain(args []string, out io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(out, "usage: baton brain link <project> [note] | status <project> | autolink")
		return 2
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	v := brain.Open(e.cfg.VaultPath, e.cfg.BrainLockDir)
	switch args[0] {
	case "autolink":
		n, err := autoLink(e)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(out, "%d projects linked\n", n)
	case "link":
		if len(args) < 2 {
			return 2
		}
		p, err := projects.Get(e.db, args[1])
		if err != nil {
			return fail(err)
		}
		if len(args) == 2 {
			notes, err := v.ProjectNotes()
			if err != nil {
				return fail(err)
			}
			for _, m := range brain.Match(lastElem(p.Name), notes) {
				fmt.Fprintln(out, m)
			}
			return 0
		}
		if err := projects.SetBrainNote(e.db, p.ID, args[2]); err != nil {
			return fail(err)
		}
		fmt.Fprintf(out, "%s -> %s\n", p.Name, args[2])
	case "status":
		if len(args) < 2 {
			return 2
		}
		p, err := projects.Get(e.db, args[1])
		if err != nil {
			return fail(err)
		}
		if p.BrainNote == "" {
			return fail(fmt.Errorf("%s has no linked brain note", p.Name))
		}
		text, updated, err := v.Status(p.BrainNote)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(out, "%s (updated %s)\n\n%s\n", p.BrainNote, updated, text)
	default:
		return 2
	}
	return 0
}
