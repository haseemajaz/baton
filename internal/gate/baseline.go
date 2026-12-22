package gate

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// BaselineChecks are the checks whose findings can be baselined.
var BaselineChecks = []string{"ruff", "eslint", "shellcheck", "psscriptanalyzer"}

// Baseline runs check over the whole project at root and stores its current
// findings as normalized file:rule:message lines in dir/<check>.txt, where dir
// is the project's baselines directory.
func Baseline(ctx context.Context, root, check, dir string) error {
	if !slices.Contains(BaselineChecks, check) {
		return fmt.Errorf("gate: %s has no baseline support (supported: %s)", check, strings.Join(BaselineChecks, ", "))
	}
	var findings []string
	found := false
	for _, c := range Plan(root, ModeFull, nil, nil) {
		if c.Name != check {
			continue
		}
		found = true
		r, f := runOne(ctx, root, c, nil)
		if r.Missing != "" {
			return fmt.Errorf("gate: baseline %s: %s not installed", check, r.Missing)
		}
		if !r.OK && len(f) == 0 {
			return fmt.Errorf("gate: baseline %s failed without parsable findings:\n%s", check, tail(r.Output, MaxOutputLines))
		}
		findings = append(findings, f...)
	}
	if !found {
		return fmt.Errorf("gate: baseline %s: check does not apply to %s", check, root)
	}
	slices.Sort(findings)
	findings = slices.Compact(findings)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("gate: baseline: %w", err)
	}
	body := strings.Join(findings, "\n")
	if body != "" {
		body += "\n"
	}
	return writeAtomic(filepath.Join(dir, check+".txt"), []byte(body), 0o644)
}

// LoadBaseline reads dir/<check>.txt. No file means no baseline: nil, nil.
func LoadBaseline(dir, check string) (map[string]bool, error) {
	f, err := os.Open(filepath.Join(dir, check+".txt"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("gate: baseline: %w", err)
	}
	defer func() { _ = f.Close() }()
	known := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			known[l] = true
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("gate: baseline: %w", err)
	}
	return known, nil
}

// ApplyBaselines loads the stored baseline for every check that has a
// findings format.
func ApplyBaselines(checks []Check, dir string) error {
	for i := range checks {
		if checks[i].Format == "" {
			continue
		}
		bl, err := LoadBaseline(dir, checks[i].Name)
		if err != nil {
			return err
		}
		checks[i].Baseline = bl
	}
	return nil
}

// FilterNew returns the findings not in baseline, in order.
func FilterNew(findings []string, baseline map[string]bool) []string {
	var out []string
	for _, f := range findings {
		if !baseline[f] {
			out = append(out, f)
		}
	}
	return out
}

var (
	ruffLine       = regexp.MustCompile(`^(.+?):\d+:\d+: (\S+?):? (.*)$`)
	shellcheckLine = regexp.MustCompile(`^(.+?):\d+:\d+: \w+: (.*) \[(SC\d+)\]$`)
	psLine         = regexp.MustCompile(`^(.+?):\d+:(\w+):(.*)$`)
	eslintRule     = regexp.MustCompile(`^\s+\d+:\d+\s+(?:error|warning)\s+(.*?)\s{2,}(\S+)$`)
	eslintNoRule   = regexp.MustCompile(`^\s+\d+:\d+\s+(?:error|warning)\s+(.*)$`)
	spaces         = regexp.MustCompile(`\s+`)
)

// parseFindings turns tool output into normalized file:rule:message lines.
// Paths become relative to the project root (prefixed with the unit dir);
// workdir is the absolute dir the tool ran in.
func parseFindings(format, dir, workdir, out string) []string {
	var findings []string
	add := func(file, rule, msg string) {
		file = filepath.ToSlash(file)
		if filepath.IsAbs(file) {
			file = relTo(workdir, file)
		}
		file = path.Join(dir, strings.TrimPrefix(file, "./"))
		msg = spaces.ReplaceAllString(strings.TrimSpace(msg), " ")
		findings = append(findings, file+":"+rule+":"+msg)
	}
	eslintFile := ""
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		switch format {
		case "ruff":
			if m := ruffLine.FindStringSubmatch(line); m != nil {
				add(m[1], m[2], strings.TrimPrefix(m[3], "[*] "))
			}
		case "shellcheck":
			if m := shellcheckLine.FindStringSubmatch(line); m != nil {
				add(m[1], m[3], m[2])
			}
		case "psscriptanalyzer":
			if m := psLine.FindStringSubmatch(line); m != nil {
				add(m[1], m[2], m[3])
			}
		case "eslint":
			switch {
			case strings.TrimSpace(line) == "":
			case !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t"):
				eslintFile = strings.TrimSpace(line)
			case eslintFile == "":
			default:
				if m := eslintRule.FindStringSubmatch(line); m != nil {
					add(eslintFile, m[2], m[1])
				} else if m := eslintNoRule.FindStringSubmatch(line); m != nil {
					add(eslintFile, "", m[1])
				}
			}
		}
	}
	return findings
}

// relTo makes an absolute path relative to base, trying base's resolved form
// too (macOS /var -> /private/var).
func relTo(base, p string) string {
	bases := []string{base}
	if r, err := filepath.EvalSymlinks(base); err == nil {
		bases = append(bases, r)
	}
	for _, b := range bases {
		if rel, err := filepath.Rel(b, filepath.FromSlash(p)); err == nil && !strings.HasPrefix(rel, "..") {
			return filepath.ToSlash(rel)
		}
	}
	return p
}

func writeAtomic(p string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".tmp*")
	if err != nil {
		return fmt.Errorf("gate: write %s: %w", p, err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("gate: write %s: %w", p, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("gate: write %s: %w", p, err)
	}
	if err := os.Chmod(tmp.Name(), perm); err != nil {
		return fmt.Errorf("gate: write %s: %w", p, err)
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		return fmt.Errorf("gate: write %s: %w", p, err)
	}
	return nil
}
