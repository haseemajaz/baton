package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"baton/internal/configdoc"
)

func init() {
	register("example-config", "write config.example.toml from the config structs (-check: only compare)", runExampleConfig)
}

func runExampleConfig(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("example-config", flag.ContinueOnError)
	fs.SetOutput(errOut)
	src := fs.String("src", "internal/config", "folder of the config package sources")
	dst := fs.String("out", "config.example.toml", "file to write")
	check := fs.Bool("check", false, "do not write: exit 1 when the file differs")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	b, err := configdoc.Generate(*src)
	if err != nil {
		fmt.Fprintln(errOut, "release-tool example-config:", err)
		return 2
	}
	if *check {
		got, err := os.ReadFile(*dst)
		if err != nil || string(got) != string(b) {
			fmt.Fprintf(out, "%s is out of date: run `make example-config`\n", *dst)
			return 1
		}
		return 0
	}
	if err := os.WriteFile(*dst, b, 0o644); err != nil {
		fmt.Fprintln(errOut, "release-tool example-config:", err)
		return 2
	}
	fmt.Fprintf(out, "wrote %s\n", *dst)
	return 0
}
