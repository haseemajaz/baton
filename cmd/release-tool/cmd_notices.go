package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"baton/internal/notices"
	"baton/internal/sbom"
)

func init() {
	register("notices", "write THIRD_PARTY_NOTICES.md from the module cache and web/node_modules (-check: only compare)", runNotices)
	register("sbom", "write a CycloneDX SBOM of a release binary and the web UI's npm packages", runSBOM)
}

func runNotices(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("notices", flag.ContinueOnError)
	fs.SetOutput(errOut)
	root := fs.String("root", ".", "repository root")
	pkg := fs.String("pkg", "./cmd/baton", "main package whose dependencies are listed")
	dst := fs.String("out", "THIRD_PARTY_NOTICES.md", "file to write")
	check := fs.Bool("check", false, "do not write: exit 1 when the file differs")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	doc, err := notices.Collect(*root, *pkg)
	if err != nil {
		fmt.Fprintln(errOut, "release-tool notices:", err)
		return 2
	}
	text := notices.Render(doc)
	if *check {
		got, err := os.ReadFile(*dst)
		if err != nil || string(got) != text {
			fmt.Fprintf(out, "%s is out of date: run `make notices`\n", *dst)
			return 1
		}
		fmt.Fprintf(out, "%s is up to date (%d Go modules, %d npm packages)\n", *dst, len(doc.Go), len(doc.NPM))
		return 0
	}
	if err := os.WriteFile(*dst, []byte(text), 0o644); err != nil {
		fmt.Fprintln(errOut, "release-tool notices:", err)
		return 2
	}
	fmt.Fprintf(out, "wrote %s (%d Go modules, %d npm packages, %d fonts)\n", *dst, len(doc.Go), len(doc.NPM), len(doc.Fonts))
	return 0
}

func runSBOM(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("sbom", flag.ContinueOnError)
	fs.SetOutput(errOut)
	bin := fs.String("binary", "", "release binary to describe")
	version := fs.String("version", "", "release version (the tag, e.g. v1.2.3)")
	root := fs.String("root", ".", "repository root (web/package-lock.json, module cache)")
	dst := fs.String("out", "", "file to write")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *bin == "" || *version == "" || *dst == "" {
		fmt.Fprintln(errOut, "usage: release-tool sbom -binary FILE -version TAG -out FILE [-root DIR]")
		return 2
	}
	b, err := sbom.Generate(sbom.Options{Binary: *bin, Version: *version, Lock: filepath.Join(*root, "web", "package-lock.json"), Root: *root})
	if err != nil {
		fmt.Fprintln(errOut, "release-tool sbom:", err)
		return 2
	}
	if err := os.WriteFile(*dst, b, 0o644); err != nil {
		fmt.Fprintln(errOut, "release-tool sbom:", err)
		return 2
	}
	fmt.Fprintf(out, "wrote %s\n", *dst)
	return 0
}
