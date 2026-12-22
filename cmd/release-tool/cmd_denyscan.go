package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"baton/internal/denyscan"
)

func init() {
	register("denyscan", "scan a tree for denylisted private terms (exit 1 on any hit)", runDenyscan)
	register("project-terms", "print project and folder names as denylist terms", runProjectTerms)
}

// loadDenylist merges every source given: plain files and a plain list in an environment variable (a
// repository secret in CI).
func loadDenylist(plain []string, envName string) (*denyscan.Denylist, error) {
	d, err := denyscan.ParseTerms(strings.NewReader(""))
	if err != nil {
		return nil, err
	}
	for _, p := range plain {
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		l, err := denyscan.ParseTerms(f)
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		d.Merge(l)
	}
	if envName != "" {
		if v := os.Getenv(envName); strings.TrimSpace(v) != "" {
			l, err := denyscan.ParseTerms(strings.NewReader(v))
			if err != nil {
				return nil, fmt.Errorf("$%s: %w", envName, err)
			}
			d.Merge(l)
		}
	}
	return d, nil
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func runDenyscan(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("denyscan", flag.ContinueOnError)
	fs.SetOutput(errOut)
	var plain, plainAllow, skipDirs multi
	fs.Var(&plain, "denylist", "plain denylist file (repeatable)")
	fs.Var(&plainAllow, "allowlist", "plain allowlist file (repeatable)")
	fs.Var(&skipDirs, "skip-dir", "folder name not to enter (repeatable; .git and node_modules always)")
	envName := fs.String("env", "", "name of an environment variable holding a plain denylist (a CI secret)")
	allowEnv := fs.String("allow-env", "", "name of an environment variable holding a plain allowlist (a CI secret)")
	quiet := fs.Bool("quiet", false, "do not list allowlisted hits")
	redact := fs.Bool("redact", false, "print no term, reason or user name: a hit is a place and a short term id (for a public log)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(errOut, "usage: release-tool denyscan [flags] <dir>")
		return 2
	}
	d, err := loadDenylist(plain, *envName)
	if err != nil {
		fmt.Fprintln(errOut, "release-tool denyscan:", err)
		return 2
	}
	if d.Len() == 0 {
		// A scan with an empty denylist would pass everything: refuse.
		fmt.Fprintln(errOut, "release-tool denyscan: the denylist is empty; give -denylist or -env")
		return 2
	}
	al := &denyscan.Allowlist{}
	for _, p := range plainAllow {
		f, err := os.Open(p)
		if err != nil {
			fmt.Fprintln(errOut, "release-tool denyscan:", err)
			return 2
		}
		a, err := denyscan.ParseAllowlist(f)
		_ = f.Close()
		if err != nil {
			fmt.Fprintf(errOut, "release-tool denyscan: %s: %v\n", p, err)
			return 2
		}
		al.Rules = append(al.Rules, a.Rules...)
	}
	if *allowEnv != "" {
		if v := os.Getenv(*allowEnv); strings.TrimSpace(v) != "" {
			a, err := denyscan.ParseAllowlist(strings.NewReader(v))
			if err != nil {
				fmt.Fprintf(errOut, "release-tool denyscan: $%s: %v\n", *allowEnv, err)
				return 2
			}
			al.Rules = append(al.Rules, a.Rules...)
		}
	}
	res, err := denyscan.ScanDir(fs.Arg(0), d, al, denyscan.Options{SkipDirs: skipDirs, Redact: *redact})
	if err != nil {
		fmt.Fprintln(errOut, "release-tool denyscan:", err)
		return 2
	}
	fmt.Fprintf(out, "denylist scan: %d terms, %d files (%d binary: path only), %d hits, %d allowlisted\n",
		d.Len(), res.Files, res.Binary, len(res.Hits), len(res.Allowed))
	if !*quiet && !*redact {
		for _, h := range res.Allowed {
			fmt.Fprintln(out, "  allowed:", h)
		}
	}
	for _, h := range res.Hits {
		fmt.Fprintln(out, "  HIT:", h)
	}
	if len(res.Hits) > 0 {
		return 1
	}
	return 0
}

func runProjectTerms(args []string, out, errOut io.Writer) int {
	fs := flag.NewFlagSet("project-terms", flag.ContinueOnError)
	fs.SetOutput(errOut)
	var dirs multi
	fs.Var(&dirs, "dir", "folder whose entry names are terms (repeatable; a missing one is skipped)")
	registry := fs.String("registry", "", "file with the JSON of `baton projects --json` ('-' = stdin)")
	skipFile := fs.String("skip", "", "skip list file")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var reg []byte
	switch *registry {
	case "":
	case "-":
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintln(errOut, "release-tool project-terms:", err)
			return 2
		}
		reg = b
	default:
		b, err := os.ReadFile(*registry)
		if err != nil {
			fmt.Fprintln(errOut, "release-tool project-terms:", err)
			return 2
		}
		reg = b
	}
	var skip *denyscan.SkipList
	if *skipFile != "" {
		f, err := os.Open(*skipFile)
		if err != nil {
			fmt.Fprintln(errOut, "release-tool project-terms:", err)
			return 2
		}
		skip, err = denyscan.ParseSkipList(f)
		_ = f.Close()
		if err != nil {
			fmt.Fprintln(errOut, "release-tool project-terms:", err)
			return 2
		}
	}
	var existing []string
	for _, d := range dirs {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			existing = append(existing, d)
		}
	}
	terms, err := denyscan.ProjectTerms(reg, existing, skip)
	if err != nil {
		fmt.Fprintln(errOut, "release-tool project-terms:", err)
		return 2
	}
	for _, t := range terms {
		fmt.Fprintln(out, t)
	}
	return 0
}
