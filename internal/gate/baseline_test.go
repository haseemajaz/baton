package gate

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseFindings(t *testing.T) {
	tests := []struct {
		name, format, dir, out string
		want                   []string
	}{
		{"ruff", "ruff", "", "a.py:1:8: F401 [*] `os` imported but unused\na.py:3:9: E711 Comparison to `None`  should be `cond is None`\nFound 2 errors.\n[*] 1 fixable with the `--fix` option.\n",
			[]string{"a.py:F401:`os` imported but unused", "a.py:E711:Comparison to `None` should be `cond is None`"}},
		{"ruff in unit dir", "ruff", "py", "./pkg/a.py:1:8: F401 `os` imported but unused\n", []string{"py/pkg/a.py:F401:`os` imported but unused"}},
		{"shellcheck", "shellcheck", "", "b.sh:2:6: note: Double quote to prevent globbing and word splitting. [SC2086]\nb.sh:3:1: warning: Use 'cd ... || exit'. [SC2164]\n",
			[]string{"b.sh:SC2086:Double quote to prevent globbing and word splitting.", "b.sh:SC2164:Use 'cd ... || exit'."}},
		{"psscriptanalyzer", "psscriptanalyzer", "", "c.ps1:1:PSAvoidUsingWriteHost:File 'c.ps1' uses Write-Host: avoid it.\nnoise\n",
			[]string{"c.ps1:PSAvoidUsingWriteHost:File 'c.ps1' uses Write-Host: avoid it."}},
		{"eslint", "eslint", "web", "\n/WORK/src/a.ts\n  1:7   error    'x' is assigned a value but never used  no-unused-vars\n  3:1   warning  Unexpected console statement           no-console\n\nsrc/b.ts\n  0:0  error  Parsing error: Unexpected token\n\n✖ 3 problems (2 errors, 1 warning)\n",
			[]string{"web/src/a.ts:no-unused-vars:'x' is assigned a value but never used", "web/src/a.ts:no-console:Unexpected console statement", "web/src/b.ts::Parsing error: Unexpected token"}},
		{"unknown", "nope", "", "a:1:1: x\n", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := strings.ReplaceAll(tt.out, "/WORK", "/work/web")
			got := parseFindings(tt.format, tt.dir, "/work/web", out)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("got %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestBaselineFiltersKnownFindings(t *testing.T) {
	known := map[string]bool{"a.sh:SC2086:Double quote": true}
	if got := FilterNew([]string{"a.sh:SC2086:Double quote", "b.sh:SC2164:Use cd"}, known); !slices.Equal(got, []string{"b.sh:SC2164:Use cd"}) {
		t.Fatalf("FilterNew = %v", got)
	}
	if got := FilterNew([]string{"x"}, nil); !slices.Equal(got, []string{"x"}) {
		t.Fatalf("FilterNew nil baseline = %v", got)
	}

	emit := func(lines ...string) Check {
		return Check{Name: "shellcheck", Format: "shellcheck", Blocking: true, Baseline: known,
			Cmd: []string{"sh", "-c", "printf '%s\\n' \"$@\"; exit 1", "sh"}}.withArgs(lines...)
	}
	root := t.TempDir()
	tests := []struct {
		name   string
		check  Check
		status string
	}{
		{"only known findings warn", emit("a.sh:7:1: note: Double quote [SC2086]"), "warn"},
		{"new finding fails", emit("a.sh:7:1: note: Double quote [SC2086]", "b.sh:1:1: warning: Use cd [SC2164]"), "FAIL"},
		{"unparsable failure stays failure", emit("shellcheck crashed"), "FAIL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Run(context.Background(), root, []Check{tt.check})[0]
			if r.Status() != tt.status {
				t.Fatalf("status = %s, want %s\n%s", r.Status(), tt.status, r.Output)
			}
			if tt.status == "FAIL" && strings.Contains(tt.name, "new") && (!strings.Contains(r.Output, "b.sh:SC2164") || strings.Contains(r.Output, "a.sh:SC2086")) {
				t.Fatalf("output should list only new findings: %q", r.Output)
			}
		})
	}
}

func TestBaselineEndToEnd(t *testing.T) {
	needBin(t, "shellcheck")
	root := newRepo(t)
	writeFile(t, root, "a.sh", "#!/bin/sh\necho $1\n")
	commitAll(t, root)
	dir := filepath.Join(t.TempDir(), "baselines", "proj")
	if err := Baseline(context.Background(), root, "shellcheck", dir); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dir, "shellcheck.txt")); !strings.Contains(got, "a.sh:SC2086:") {
		t.Fatalf("baseline file = %q", got)
	}
	bl, err := LoadBaseline(dir, "shellcheck")
	if err != nil || len(bl) != 1 {
		t.Fatalf("LoadBaseline = %v %v", bl, err)
	}
	if bl, err := LoadBaseline(dir, "ruff"); err != nil || bl != nil {
		t.Fatalf("missing baseline = %v %v", bl, err)
	}

	policy := map[string]bool{"shellcheck": true}
	run := func() Result {
		checks := Plan(root, ModeFull, nil, policy)
		if err := ApplyBaselines(checks, dir); err != nil {
			t.Fatal(err)
		}
		c, ok := findCheck(checks, "shellcheck")
		if !ok {
			t.Fatal("no shellcheck check")
		}
		return Run(context.Background(), root, []Check{c})[0]
	}
	if r := run(); r.Status() != "warn" {
		t.Fatalf("known finding: %s\n%s", r.Status(), r.Output)
	}
	writeFile(t, root, "b.sh", "#!/bin/sh\ncd /tmp\n")
	runGit(t, root, "add", "b.sh")
	if r := run(); r.Status() != "FAIL" || !strings.Contains(r.Output, "b.sh:SC2164") {
		t.Fatalf("new finding: %s\n%s", r.Status(), r.Output)
	}
	if err := Baseline(context.Background(), root, "gofmt", dir); err == nil {
		t.Fatal("baseline for unsupported check accepted")
	}
	if err := Baseline(context.Background(), root, "ruff", dir); err == nil {
		t.Fatal("baseline for check that does not apply accepted")
	}
}

func TestRuffFindingsReal(t *testing.T) {
	needBin(t, "ruff")
	root := newRepo(t)
	writeFile(t, root, "pyproject.toml", "[project]\nname = \"x\"\nversion = \"0\"\n")
	writeFile(t, root, "a.py", "import os\n")
	c, ok := findCheck(Plan(root, ModeFast, []string{"a.py"}, map[string]bool{"ruff": true}), "ruff")
	if !ok {
		t.Fatal("no ruff check")
	}
	c.Baseline = map[string]bool{"a.py:F401:`os` imported but unused": true}
	r := Run(context.Background(), root, []Check{c})[0]
	if r.Status() != "warn" {
		t.Fatalf("ruff with baseline = %s\n%s", r.Status(), r.Output)
	}
	_ = os.Remove(filepath.Join(root, "a.py"))
}

func (c Check) withArgs(args ...string) Check {
	c.Cmd = append(slices.Clone(c.Cmd), args...)
	return c
}
