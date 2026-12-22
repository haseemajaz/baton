// Package audit runs the deterministic standards checks over a project and
// keeps the resulting proposals (spec 5.7, 5.10). Checks only read; a
// proposal reaches the repo's BACKLOG.md only through Accept.
package audit

import (
	"baton/internal/gate"
	"bufio"
	"bytes"
	"context"
	"crypto/sha1" // fingerprint only, not security relevant
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"baton/internal/config"
	"baton/internal/projects"
)

// Scan limits. Check runs over every tracked project, so it stays shallow.
const (
	maxDepth    = 12
	maxFiles    = 50000
	maxFileSize = 2 << 20 // bytes; larger files are not read
	maxTLSLines = 10      // line numbers listed per file
	gitTimeout  = 5 * time.Second
	lsTimeout   = 10 * time.Second
	leakTimeout = 60 * time.Second
	maxIgnored  = 2000 // git-ignored entries passed to gitleaks
)

// skipDirs are never descended into (by base name): dependency, build and
// cache trees. gitleaks gets the same list as an allowlist.
var skipDirs = map[string]bool{
	"node_modules": true, ".git": true, ".venv": true, "venv": true, "vendor": true,
	"dist": true, "build": true, "__pycache__": true, ".mypy_cache": true,
	".pytest_cache": true, ".ruff_cache": true, ".next": true, ".cache": true,
	"Pods": true, "DerivedData": true, ".gradle": true, ".terraform": true,
}

// gitleaksBin is the gitleaks binary; tests point it elsewhere.
var gitleaksBin = "gitleaks"

// TLSAllow marks a line as an accepted exception (same marker as the gate).
const TLSAllow = gate.TLSAllow

// tlsLine uses the gate's rule so the audit and the pre-commit hook agree.
func tlsLine(l string) bool { return gate.TLSLine(l) }

// FP is the proposal fingerprint: first 8 hex chars of sha1(check:detail).
func FP(check, detail string) string {
	sum := sha1.Sum([]byte(check + ":" + detail))
	return hex.EncodeToString(sum[:])[:8]
}

// Check runs all checks on p and returns open proposals; rules are the git
// identity rules ([[audit.identity]]). It never writes.
func Check(p projects.Project, rules []config.IdentityRule) []Proposal {
	return CheckContext(context.Background(), p, rules)
}

// CheckContext is Check with cancellation.
func CheckContext(ctx context.Context, p projects.Project, rules []config.IdentityRule) []Proposal {
	pid := p.ID
	if pid == "" {
		pid = projects.ID(p.Path)
	}
	name := p.Name
	if name == "" {
		name = filepath.Base(p.Path)
	}
	a := &auditor{ctx: ctx, p: p, name: name, pid: pid, rules: rules}
	a.hasGit = p.Git || exists(filepath.Join(p.Path, ".git"))
	if a.hasGit && exists(filepath.Join(p.Path, ".git")) {
		a.ignored = gitIgnored(ctx, p.Path)
	}
	a.walk()

	a.checkGit()
	a.checkTests()
	a.checkDocs()
	a.checkLockfiles()
	a.checkSecrets()
	a.checkTLS()
	return a.out
}

type entry struct {
	rel  string // slash-separated, relative to the project root
	size int64
}

type auditor struct {
	ctx       context.Context
	p         projects.Project
	name, pid string
	hasGit    bool
	ignored   []string        // git-ignored entries, dirs end in '/'
	ignoreSet map[string]bool // same, without trailing '/'
	files     []entry
	out       []Proposal
	rules     []config.IdentityRule
}

func (a *auditor) add(kind byte, check, detail, title string, prio int, tag string, body ...string) {
	a.out = append(a.out, Proposal{
		ProjectID: a.pid, FP: FP(check, detail), Kind: kind, Title: title,
		Body: strings.Join(body, "\n"), Priority: prio, Tags: []string{tag}, Status: StatusOpen,
	})
}

// where names a project subdirectory in titles ("x" or "x/backend").
func (a *auditor) where(dir string) string {
	if dir == "." || dir == "" {
		return a.name
	}
	return a.name + "/" + dir
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// walk collects regular files below the root within the scan limits.
func (a *auditor) walk() {
	a.ignoreSet = make(map[string]bool, len(a.ignored))
	for _, e := range a.ignored {
		a.ignoreSet[strings.TrimSuffix(e, "/")] = true
	}
	var rec func(dir, rel string, depth int)
	rec = func(dir, rel string, depth int) {
		if len(a.files) >= maxFiles || a.ctx.Err() != nil {
			return
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range ents {
			r := e.Name()
			if rel != "" {
				r = rel + "/" + e.Name()
			}
			if a.ignoreSet[r] {
				continue
			}
			switch {
			case e.IsDir():
				if skipDirs[e.Name()] || depth >= maxDepth {
					continue
				}
				rec(filepath.Join(dir, e.Name()), r, depth+1)
			case e.Type().IsRegular():
				fi, err := e.Info()
				if err != nil {
					continue
				}
				a.files = append(a.files, entry{rel: r, size: fi.Size()})
				if len(a.files) >= maxFiles {
					return
				}
			}
		}
	}
	rec(a.p.Path, "", 0)
}

func (a *auditor) topLevel() []string {
	var out []string
	for _, f := range a.files {
		if !strings.Contains(f.rel, "/") {
			out = append(out, f.rel)
		}
	}
	return out
}

func (a *auditor) checkGit() {
	if !a.hasGit {
		a.add('D', "no-git", "project", "Put "+a.name+" under local git", 2, "git",
			"Context: "+a.name+" has no git repository, so changes are neither versioned nor gated.",
			"Options: (a) git init with the "+a.p.Profile+" profile identity and a .gitignore; (b) ignore the project in baton.",
			"Recommendation: (a), local only, nothing is pushed.")
		return
	}
	if !exists(filepath.Join(a.p.Path, ".git")) {
		return // registry says git but the tree has none: nothing to read
	}
	if _, err := exec.LookPath("git"); err != nil {
		return
	}
	email, ok := gitConfig(a.ctx, a.p.Path, "user.email")
	if !ok {
		return
	}
	email = strings.TrimSpace(email)
	shown := email
	if shown == "" {
		shown = "(unset)"
	}
	var name string
	nameRead, nameOK := false, false
	for _, r := range a.rules {
		if r.Profile != a.p.Profile || (r.PathContains != "" && !strings.Contains(a.p.Path, r.PathContains)) {
			continue
		}
		if r.Email != "" && !strings.EqualFold(email, r.Email) {
			a.add('T', "identity", "email="+r.Email, "Set git user.email to "+r.Email+" in "+a.name, 2, "git",
				"Context: effective user.email is "+shown+"; the "+r.Profile+" profile expects "+r.Email+".")
		}
		if r.NotEmail != "" && strings.EqualFold(email, r.NotEmail) {
			a.add('T', "identity", "email!="+domainLabel(r.NotEmail), "Use another git email in "+a.name, 2, "git",
				"Context: effective user.email is "+r.NotEmail+", which the "+r.Profile+" profile must not use; set a repo-local address.")
		}
		if r.Name == "" {
			continue
		}
		if !nameRead {
			name, nameOK = gitConfig(a.ctx, a.p.Path, "user.name")
			name, nameRead = strings.TrimSpace(name), true
		}
		if nameOK && name != r.Name {
			shownName := name
			if shownName == "" {
				shownName = "(unset)"
			}
			a.add('T', "identity", "name="+r.Name, "Set git user.name to "+r.Name+" in "+a.name, 2, "git",
				"Context: effective user.name is "+shownName+"; the rule for "+r.Profile+" projects expects "+r.Name+".")
		}
	}
}

// domainLabel is the first label of an address's domain ("a@acme.example"
// -> "acme"): the fingerprint detail of a not_email rule.
func domainLabel(addr string) string {
	_, dom, _ := strings.Cut(strings.ToLower(addr), "@")
	label, _, _ := strings.Cut(dom, ".")
	if label == "" {
		return strings.ToLower(addr)
	}
	return label
}

// gitConfig returns the effective value of key; ok=false when git failed
// for another reason than "unset".
func gitConfig(ctx context.Context, dir, key string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	out, err := gitCmd(ctx, dir, "config", key).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 && ctx.Err() == nil {
			return "", true
		}
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

func gitCmd(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	return cmd
}

// gitIgnored lists untracked ignored entries (directories collapsed, with a
// trailing '/'). Errors yield nil: the walk then simply sees more files.
func gitIgnored(ctx context.Context, dir string) []string {
	if _, err := exec.LookPath("git"); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, lsTimeout)
	defer cancel()
	out, err := gitCmd(ctx, dir, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z").Output()
	if err != nil {
		return nil
	}
	var res []string
	for _, e := range bytes.Split(out, []byte{0}) {
		if len(e) > 0 {
			res = append(res, string(e))
		}
	}
	return res
}

var sourceExt = map[string]bool{
	".go": true, ".py": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true, ".mjs": true,
	".cjs": true, ".ps1": true, ".psm1": true, ".sh": true, ".swift": true, ".cs": true,
	".java": true, ".kt": true, ".rs": true, ".rb": true,
}

var testGlobs = []string{
	"*_test.go", "test_*.py", "*_test.py",
	"*.test.ts", "*.test.tsx", "*.spec.ts", "*.spec.tsx",
	"*.test.js", "*.test.jsx", "*.spec.js", "*.spec.jsx", "*.test.mjs",
	"*.Tests.ps1", "*Tests.swift", "*Tests.cs", "*Test.java", "*Test.kt", "*_spec.rb", "*.bats",
}

func matchAny(name string, globs []string) bool {
	for _, g := range globs {
		if ok, _ := path.Match(g, name); ok {
			return true
		}
	}
	return false
}

func (a *auditor) checkTests() {
	var source bool
	for _, f := range a.files {
		base := path.Base(f.rel)
		if matchAny(base, testGlobs) {
			return
		}
		if sourceExt[strings.ToLower(path.Ext(base))] {
			source = true
		}
	}
	if !source {
		return
	}
	a.add('T', "no-tests", "project", "Add tests to "+a.name, 2, "quality",
		"Context: no test files found (Go, pytest, Vitest/Jest, Pester or similar); changes cannot be verified by the gate.")
}

func (a *auditor) checkDocs() {
	var readme, agents bool
	for _, n := range a.topLevel() {
		up := strings.ToUpper(n)
		if up == "README" || strings.HasPrefix(up, "README.") {
			readme = true
		}
		if n == "AGENTS.md" || n == "CLAUDE.md" {
			agents = true
		}
	}
	if !readme {
		a.add('T', "no-readme", "project", "Add a README to "+a.name, 3, "docs",
			"Context: no README at the project root; purpose, setup and run steps are undocumented.")
	}
	if !agents {
		a.add('T', "no-agents", "project", "Add AGENTS.md to "+a.name, 3, "docs",
			"Context: no AGENTS.md or CLAUDE.md at the project root; agents get no project-specific rules.")
	}
}

var (
	pyLocks   = []string{"uv.lock", "poetry.lock", "pdm.lock", "Pipfile.lock", "pylock.toml"}
	nodeLocks = []string{"package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "pnpm-lock.yaml", "bun.lockb", "bun.lock", "deno.lock"}
)

func (a *auditor) checkLockfiles() {
	byDir := map[string][]string{} // dir -> base names
	for _, f := range a.files {
		d := path.Dir(f.rel)
		byDir[d] = append(byDir[d], path.Base(f.rel))
	}
	hasLock := func(dir string, locks []string) bool {
		for d := dir; ; d = path.Dir(d) {
			for _, n := range byDir[d] {
				if slices.Contains(locks, n) {
					return true
				}
			}
			if d == "." || d == "/" {
				return false
			}
		}
	}
	dirs := make([]string, 0, len(byDir))
	for d := range byDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	for _, d := range dirs {
		names := byDir[d]
		var reqs []string
		var pyproject, pipfile, pkg bool
		for _, n := range names {
			switch {
			case n == "pyproject.toml":
				pyproject = true
			case n == "Pipfile":
				pipfile = true
			case n == "package.json":
				pkg = true
			case strings.HasPrefix(n, "requirements") && strings.HasSuffix(n, ".txt"):
				reqs = append(reqs, n)
			}
		}
		if (len(reqs) > 0 || pipfile || (pyproject && pyprojectHasDeps(a.abs(d, "pyproject.toml")))) && !hasLock(d, pyLocks) {
			pinned := len(reqs) > 0 && !pipfile
			for _, r := range reqs {
				if !requirementsPinned(a.abs(d, r)) {
					pinned = false
				}
			}
			if !pinned {
				a.add('T', "py-lock", d, "Add a Python lockfile to "+a.where(d), 2, "deps",
					"Context: no uv.lock or poetry.lock and requirements*.txt are not fully pinned with ==; installs are not reproducible.")
			}
		}
		if pkg && packageHasDeps(a.abs(d, "package.json")) && !hasLock(d, nodeLocks) {
			a.add('T', "node-lock", d, "Commit a Node lockfile in "+a.where(d), 2, "deps",
				"Context: package.json declares dependencies but there is no package-lock.json, pnpm-lock.yaml or yarn.lock.")
		}
	}
}

func (a *auditor) abs(dir, name string) string {
	return filepath.Join(a.p.Path, filepath.FromSlash(dir), name)
}

func readSmall(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxFileSize))
}

// requirementsPinned reports whether every requirement line pins with ==.
// Options (-r, -c, --hash, ...) and comments are ignored.
func requirementsPinned(p string) bool {
	b, err := readSmall(p)
	if err != nil {
		return false
	}
	text := strings.ReplaceAll(string(b), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\\\n", " ")
	for _, l := range strings.Split(text, "\n") {
		if i := strings.Index(l, " #"); i >= 0 {
			l = l[:i]
		}
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "-") {
			continue
		}
		if !strings.Contains(l, "==") {
			return false
		}
	}
	return true
}

// pyprojectHasDeps reports whether pyproject.toml declares dependencies.
// Unparseable files count as having dependencies.
func pyprojectHasDeps(p string) bool {
	b, err := readSmall(p)
	if err != nil {
		return false
	}
	var doc struct {
		Project struct {
			Dependencies         []any          `toml:"dependencies"`
			OptionalDependencies map[string]any `toml:"optional-dependencies"`
		} `toml:"project"`
		DependencyGroups map[string]any `toml:"dependency-groups"`
		Tool             struct {
			Poetry struct {
				Dependencies map[string]any `toml:"dependencies"`
			} `toml:"poetry"`
		} `toml:"tool"`
	}
	if _, err := toml.Decode(string(b), &doc); err != nil {
		return true
	}
	poetry := len(doc.Tool.Poetry.Dependencies)
	if _, ok := doc.Tool.Poetry.Dependencies["python"]; ok {
		poetry--
	}
	return len(doc.Project.Dependencies) > 0 || len(doc.Project.OptionalDependencies) > 0 ||
		len(doc.DependencyGroups) > 0 || poetry > 0
}

// packageHasDeps reports whether package.json installs anything.
// Unparseable files count as having dependencies.
func packageHasDeps(p string) bool {
	b, err := readSmall(p)
	if err != nil {
		return false
	}
	var doc struct {
		Deps map[string]any `json:"dependencies"`
		Dev  map[string]any `json:"devDependencies"`
		Opt  map[string]any `json:"optionalDependencies"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return true
	}
	return len(doc.Deps)+len(doc.Dev)+len(doc.Opt) > 0
}

// binaryExt are never read by the TLS scan.
var binaryExt = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".ico": true, ".icns": true, ".webp": true,
	".pdf": true, ".zip": true, ".gz": true, ".tgz": true, ".zst": true, ".7z": true, ".dmg": true,
	".pkg": true, ".exe": true, ".dll": true, ".so": true, ".dylib": true, ".a": true, ".o": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".mp3": true, ".mp4": true, ".mov": true,
	".sqlite": true, ".db": true, ".pyc": true, ".jar": true, ".class": true, ".map": true,
	".xlsx": true, ".docx": true, ".pptx": true, ".lockb": true,
}

func (a *auditor) checkTLS() {
	for _, f := range a.files {
		if a.ctx.Err() != nil {
			return
		}
		base := strings.ToLower(path.Base(f.rel))
		if f.size == 0 || f.size > maxFileSize || binaryExt[path.Ext(base)] || strings.HasSuffix(base, ".min.js") || gate.TLSSkipFile(f.rel) {
			continue
		}
		lines := tlsLines(filepath.Join(a.p.Path, filepath.FromSlash(f.rel)))
		if len(lines) == 0 {
			continue
		}
		word := "line "
		if len(lines) > 1 {
			word = "lines "
		}
		shown := lines[:min(len(lines), maxTLSLines)]
		strs := make([]string, len(shown))
		for i, n := range shown {
			strs[i] = strconv.Itoa(n)
		}
		more := ""
		if len(lines) > len(shown) {
			more = fmt.Sprintf(" (+%d more)", len(lines)-len(shown))
		}
		a.add('T', "tls", f.rel, "Re-enable TLS verification in "+f.rel, 1, "security",
			"Context: "+word+strings.Join(strs, ", ")+more+" disable TLS certificate verification; trust the right CA instead (or mark a reviewed exception with "+TLSAllow+").")
	}
}

// tlsLines returns the 1-based numbers of flagged lines in a text file.
func tlsLines(p string) []int {
	b, err := readSmall(p)
	if err != nil {
		return nil
	}
	if bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0 {
		return nil // binary
	}
	var out []int
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64*1024), maxFileSize+1)
	for n := 1; sc.Scan(); n++ {
		if tlsLine(sc.Text()) {
			out = append(out, n)
		}
	}
	return out
}

type leak struct {
	RuleID string `json:"RuleID"`
	File   string `json:"File"`
}

func (a *auditor) checkSecrets() {
	if _, err := exec.LookPath(gitleaksBin); err != nil {
		return
	}
	leaks, ok := a.gitleaks()
	if !ok {
		return
	}
	byFile := map[string][]string{}
	for _, l := range leaks {
		rel := a.relFile(l.File)
		if rel == "" {
			continue
		}
		if !slices.Contains(byFile[rel], l.RuleID) {
			byFile[rel] = append(byFile[rel], l.RuleID)
		}
	}
	files := make([]string, 0, len(byFile))
	for f := range byFile {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, f := range files {
		rules := byFile[f]
		sort.Strings(rules)
		a.add('D', "gitleaks", f, "Move secret out of "+f, 1, "security",
			"Context: gitleaks reports "+f+" (rules: "+strings.Join(rules, ", ")+"); the value is not copied here.",
			"Options: (a) move it to the macOS Keychain or an untracked env file and rotate it; (b) confirm a false positive and add a gitleaks:allow comment or .gitleaksignore entry.",
			"Recommendation: (a) unless it is a test fixture; rotate if the file was ever committed or shared.")
	}
}

// relFile maps a gitleaks File (absolute or root-relative) to a slash path
// relative to the project root; "" when it is outside.
func (a *auditor) relFile(f string) string {
	roots := []string{a.p.Path}
	if r, err := filepath.EvalSymlinks(a.p.Path); err == nil && r != a.p.Path {
		roots = append(roots, r)
	}
	if !filepath.IsAbs(f) {
		return filepath.ToSlash(filepath.Clean(f))
	}
	for _, r := range roots {
		if rel, err := filepath.Rel(r, f); err == nil && !strings.HasPrefix(rel, "..") {
			return filepath.ToSlash(rel)
		}
	}
	return ""
}

// gitleaks scans the working tree. ok=false when the scan failed.
func (a *auditor) gitleaks() ([]leak, bool) {
	tmp, err := os.MkdirTemp("", "baton-audit-")
	if err != nil {
		return nil, false
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	cfg := filepath.Join(tmp, "gitleaks.toml")
	report := filepath.Join(tmp, "report.json")
	if err := os.WriteFile(cfg, []byte(a.gitleaksConfig()), 0o600); err != nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(a.ctx, leakTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, gitleaksBin, "dir", "--redact", "--no-banner", "--log-level", "error",
		"--report-format", "json", "--report-path", report, "--max-target-megabytes", "2",
		"--config", cfg, "--gitleaks-ignore-path", a.p.Path, a.p.Path)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	err = cmd.Run()
	if err == nil {
		return nil, true
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 || ctx.Err() != nil {
		return nil, false
	}
	b, err := os.ReadFile(report)
	if err != nil {
		return nil, false
	}
	var leaks []leak
	if err := json.Unmarshal(b, &leaks); err != nil {
		return nil, false
	}
	return leaks, true
}

// gitleaksConfig extends the project's .gitleaks.toml (or the default rules)
// with an allowlist for skipped and git-ignored paths, since `gitleaks dir`
// has no .gitignore support.
func (a *auditor) gitleaksConfig() string {
	roots := []string{regexp.QuoteMeta(a.p.Path)}
	if r, err := filepath.EvalSymlinks(a.p.Path); err == nil && r != a.p.Path {
		roots = append(roots, regexp.QuoteMeta(r))
	}
	dirs := make([]string, 0, len(skipDirs))
	for d := range skipDirs {
		dirs = append(dirs, regexp.QuoteMeta(d))
	}
	sort.Strings(dirs)
	alts := []string{`(?:.*/)?(?:` + strings.Join(dirs, "|") + `)/`}
	for i, e := range a.ignored {
		if i >= maxIgnored {
			break
		}
		if strings.HasSuffix(e, "/") {
			alts = append(alts, regexp.QuoteMeta(e))
		} else {
			alts = append(alts, regexp.QuoteMeta(e)+`$`)
		}
	}
	re := `^(?:` + strings.Join(roots, "|") + `)/(?:` + strings.Join(alts, "|") + `)`
	re = strings.ReplaceAll(re, "'", `\x27`) // keep the TOML literal string intact

	var b strings.Builder
	b.WriteString("[extend]\n")
	if own := filepath.Join(a.p.Path, ".gitleaks.toml"); exists(own) && !strings.Contains(own, "'") {
		b.WriteString("path = '" + own + "'\n")
	} else {
		b.WriteString("useDefault = true\n")
	}
	b.WriteString("\n[[allowlists]]\ndescription = \"baton audit: skipped and git-ignored paths\"\npaths = ['''" + re + "''']\n")
	return b.String()
}
