// Command baton orchestrates Claude Code and Codex work across the owner's projects.
package main

import (
	"fmt"
	"io"
	"os"
	"sort"
	// The monthly budget counts months in dispatch.time_zone; embedding the
	// zone database makes that work on a host without tzdata.
	_ "time/tzdata"
)

var version = "dev"

type command struct {
	help string
	run  func(args []string, out io.Writer) int
}

var commands = map[string]command{}

func register(name, help string, run func(args []string, out io.Writer) int) {
	commands[name] = command{help: help, run: run}
}

func init() {
	register("version", "print version", func(_ []string, out io.Writer) int {
		fmt.Fprintln(out, "baton", version)
		return 0
	})
}

func main() { os.Exit(run(os.Args[1:], os.Stdout)) }

func run(args []string, out io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		printUsage(out)
		return 0
	}
	c, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(os.Stderr, "baton: unknown command %q\n", args[0])
		printUsage(os.Stderr)
		return 2
	}
	return c.run(args[1:], out)
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: baton <command> [flags]")
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "  %-10s %s\n", n, commands[n].help)
	}
}
