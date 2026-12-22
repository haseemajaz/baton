// Command release-tool holds what building the public release needs: the denylist scan, third-party
// notices, the SBOM and the example configuration. It is development tooling:
// the baton binary does not contain it and the release workflow does not ship it.
package main

import (
	"fmt"
	"io"
	"os"
	"sort"
)

type command struct {
	help string
	run  func(args []string, out, errOut io.Writer) int
}

var commands = map[string]command{}

func register(name, help string, run func(args []string, out, errOut io.Writer) int) {
	commands[name] = command{help: help, run: run}
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, errOut io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		usage(out)
		return 0
	}
	c, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(errOut, "release-tool: unknown command %q\n", args[0])
		usage(errOut)
		return 2
	}
	return c.run(args[1:], out, errOut)
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: release-tool <command> [flags]")
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "  %-14s %s\n", n, commands[n].help)
	}
}
