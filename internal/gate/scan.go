package gate

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

// Baton's security scans (T-69, review round 2). An agent controls its clone: its config,
// attributes, index flags, sparse checkout, untracked files and, while the gate's own tests run, its
// refs. So the checks that guard secrets and TLS never run there. They run on a repository Baton
// controls (Baton's own repository after the import in the server role, a bare clone Baton makes in
// the local role), read only git objects of the exact commit that will be imported and merged, with a
// pinned git environment, and give gitleaks configuration only from the base commit.

// emptyTree is git's empty tree: attributes read from it are none.
const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// noGrafts is a grafts file path that cannot exist: git reads no grafts and prints no hint.
var noGrafts = filepath.Join(os.DevNull, "no-grafts")

// ScanTimeout bounds each security scan.
const ScanTimeout = 10 * time.Minute

// Names of the security scans.
const (
	ScanHistory   = "history"
	ScanUnscanned = "tls-unscanned"
	maxPatchLine  = 16 << 20
	// maxBaseBytes bounds a base file read to tell whether a finding was there before (over it: it was not).
	maxBaseBytes   = 64 << 20
	gitleaksConfig = ".gitleaks.toml"
	gitleaksIgnore = ".gitleaksignore"
)

// scanEnv is the environment of every git and gitleaks process of a scan: no system, global or user
// configuration, attributes from the empty tree, no colour, no replace refs or grafts, nothing of
// the caller's git or gitleaks variables.
func scanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_") || strings.HasPrefix(k, "GITLEAKS_") || k == "HOME" || k == "XDG_CONFIG_HOME" {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "HOME=/nonexistent", "XDG_CONFIG_HOME=/nonexistent", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_ATTR_SOURCE="+emptyTree, "GIT_NO_REPLACE_OBJECTS=1", "GIT_GRAFT_FILE="+noGrafts, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0",
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=color.ui", "GIT_CONFIG_VALUE_0=never", "GIT_CONFIG_KEY_1=core.quotePath", "GIT_CONFIG_VALUE_1=false")
}

// diffFlags make a patch show every added line as text, whatever the repository configures.
var diffFlags = []string{"--text", "--no-textconv", "--no-color", "--no-ext-diff", "--no-renames", "--unified=0", "--src-prefix=a/", "--dst-prefix=b/"}

// scanGit runs git in repo with the scan environment and returns its stdout.
func scanGit(ctx context.Context, repo string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
	cmd.Env = scanEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// CloneForScan makes dst a bare clone of branch of the repository src (objects copied, not linked)
// and checks that the branch there is tip: Baton scans its own copy, never the agent's worktree.
func CloneForScan(ctx context.Context, src, branch, tip, dst string) error {
	cmd := exec.CommandContext(ctx, "git", "clone", "--quiet", "--bare", "--no-local", "--single-branch", "--no-tags", "--branch", branch, "--", src, dst)
	cmd.Env = scanEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("copy of the run branch: %w: %s", err, strings.TrimSpace(string(out)))
	}
	got, err := scanGit(ctx, dst, "rev-parse", "--verify", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		return err
	}
	if strings.TrimSpace(got) != tip {
		return fmt.Errorf("the run branch moved: Baton's copy is at %s, the gate's tip is %s", strings.TrimSpace(got), tip)
	}
	return nil
}

// SecurityScan runs the security scans of base..tip in repo, a repository Baton controls: history
// (not shallow, base an ancestor of tip), gitleaks on what base..tip adds, gitleaks-existing on base's
// history, tls and tls-existing on the tip's blobs, tls-unscanned and allow-markers.
func SecurityScan(ctx context.Context, repo, base, tip string) []Result {
	cfgDir, err := os.MkdirTemp("", "baton-gitleaks-")
	if err != nil {
		return []Result{{Check: ScanHistory, Blocking: true, Output: err.Error()}}
	}
	defer func() { _ = os.RemoveAll(cfgDir) }()
	// Every scan runs, so a run sees all it has to fix; none runs without a whole history.
	var rs []Result
	for i, c := range SecurityChecks(base, tip, cfgDir) {
		r := RunEnv(ctx, repo, []Check{c}, scanEnv())
		rs = append(rs, r...)
		if i == 0 && ExitCode(r) != 0 {
			break
		}
	}
	return rs
}

// SecurityChecks are the scans of SecurityScan, history first; cfgDir is an empty directory for the
// base's gitleaks configuration.
func SecurityChecks(base, tip, cfgDir string) []Check {
	cs := []Check{
		{Name: ScanHistory, Blocking: true, native: func(ctx context.Context, repo string) (string, bool) {
			return historyOK(ctx, repo, base, tip, cfgDir)
		}},
		{Name: "gitleaks", Blocking: true, native: func(ctx context.Context, repo string) (string, bool) {
			return gitleaksAdded(ctx, repo, base, tip, cfgDir)
		}},
		{Name: checkMarkers, Blocking: true, native: func(ctx context.Context, repo string) (string, bool) {
			return markersAdded(ctx, repo, base, tip)
		}},
	}
	var tls *tlsScan
	tlsRun := func(ctx context.Context, repo string) (*tlsScan, error) {
		if tls == nil {
			s, err := scanTLS(ctx, repo, base, tip)
			if err != nil {
				return nil, err
			}
			tls = s
		}
		return tls, nil
	}
	cs = append(cs,
		Check{Name: "tls", Blocking: true, native: func(ctx context.Context, repo string) (string, bool) {
			s, err := tlsRun(ctx, repo)
			if err != nil {
				return err.Error(), false
			}
			if len(s.fresh) == 0 {
				return "", true
			}
			return fmt.Sprintf("%d TLS verification bypasses added by this run (only the owner allows one, with %q):\n%s",
				len(s.fresh), tlsAllow, strings.Join(s.fresh, "\n")), false
		}},
		Check{Name: "tls" + ExistingSuffix, Existing: true, native: func(ctx context.Context, repo string) (string, bool) {
			s, err := tlsRun(ctx, repo)
			if err != nil {
				return err.Error(), false
			}
			if len(s.old) == 0 {
				return "", true
			}
			return fmt.Sprintf("%d TLS verification bypasses that were there before this run:\n%s", len(s.old), strings.Join(s.old, "\n")), false
		}},
		Check{Name: ScanUnscanned, native: func(ctx context.Context, repo string) (string, bool) {
			s, err := tlsRun(ctx, repo)
			if err != nil {
				return err.Error(), false
			}
			if len(s.skipped) == 0 {
				return "", true
			}
			return fmt.Sprintf("%d files this run changed were too large or binary for the TLS scan; look at them:\n%s",
				len(s.skipped), strings.Join(s.skipped, "\n")), false
		}},
		// Last: the slowest (the base's whole history), and only informational.
		Check{Name: "gitleaks" + ExistingSuffix, Existing: true, native: func(ctx context.Context, repo string) (string, bool) {
			return gitleaksBase(ctx, repo, base, cfgDir)
		}},
	)
	for i := range cs {
		cs[i].Timeout = ScanTimeout
	}
	return cs
}

// historyOK checks that repo holds the whole history of tip, that base is an ancestor of tip, and
// writes the base's gitleaks configuration into cfgDir.
func historyOK(ctx context.Context, repo, base, tip, cfgDir string) (string, bool) {
	if base == "" || tip == "" {
		return "no base or tip to scan between: the run's base commit is unknown", false
	}
	shallow, err := scanGit(ctx, repo, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return err.Error(), false
	}
	if strings.TrimSpace(shallow) != "false" {
		return "the repository is shallow: its history cannot be scanned", false
	}
	for _, rev := range []string{base, tip} {
		if strings.HasPrefix(rev, "-") {
			return "bad revision " + rev, false
		}
		if _, err := scanGit(ctx, repo, "rev-parse", "--verify", "--quiet", rev+"^{commit}"); err != nil {
			return rev + " is not a commit of Baton's copy", false
		}
	}
	if _, err := scanGit(ctx, repo, "merge-base", "--is-ancestor", base, tip); err != nil {
		return "the run's base " + base + " is not an ancestor of its tip " + tip, false
	}
	for _, name := range []string{gitleaksConfig, gitleaksIgnore} {
		body, err := scanGit(ctx, repo, "cat-file", "blob", base+":"+name)
		switch {
		case err == nil:
		case name == gitleaksConfig:
			body = defaultGitleaksConfig // the base has none: gitleaks' own rules, nothing found on disk
		default:
			continue
		}
		if err := os.WriteFile(filepath.Join(cfgDir, name), []byte(body), 0o600); err != nil {
			return err.Error(), false
		}
	}
	return "", true
}

// defaultGitleaksConfig is gitleaks' built-in rules.
const defaultGitleaksConfig = "[extend]\nuseDefault = true\n"

// gitleaksArgs are the flags every gitleaks call of a scan gets: configuration only from cfgDir,
// which historyOK filled from the base commit.
func gitleaksArgs(cfgDir string) []string {
	return []string{"--no-banner", "--redact", "--report-format", "json", "--report-path", "-", "--exit-code", "1",
		"--gitleaks-ignore-path", cfgDir, "--config", filepath.Join(cfgDir, gitleaksConfig)}
}

// leak is what a scan reports of a gitleaks finding (gitleaks redacts the secret).
type leak struct {
	RuleID    string `json:"RuleID"`
	StartLine int    `json:"StartLine"`
	EndLine   int    `json:"EndLine"`
	File      string `json:"File"`
	Commit    string `json:"Commit"`
}

// runGitleaks runs gitleaks with args in cfgDir, stdin as given, and returns its findings. An error
// line or an exit code other than 0 (none) and 1 (findings) is an error: gitleaks passing silently
// after a failure is no scan.
func runGitleaks(ctx context.Context, cfgDir string, stdin io.Reader, args ...string) ([]leak, error) {
	bin, err := exec.LookPath("gitleaks")
	if err != nil {
		return nil, errors.New("gitleaks is not installed: Baton cannot check this run for secrets")
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = cfgDir
	cmd.Env = scanEnv()
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	code := 0
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		code = ee.ExitCode()
	case err != nil:
		return nil, fmt.Errorf("gitleaks: %w", err)
	}
	if code > 1 || gitleaksErrRe.MatchString(stderr.String()) {
		return nil, fmt.Errorf("gitleaks failed (exit %d): %s", code, lastLines(stderr.String(), 10))
	}
	var leaks []leak
	if out := bytes.TrimSpace(stdout.Bytes()); len(out) > 0 {
		if err := json.Unmarshal(out, &leaks); err != nil {
			return nil, fmt.Errorf("gitleaks report: %w", err)
		}
	}
	if code == 1 && len(leaks) == 0 {
		return nil, fmt.Errorf("gitleaks reported leaks it did not list: %s", lastLines(stderr.String(), 10))
	}
	return leaks, nil
}

// addedLine is where an added line of base..tip came from.
type addedLine struct{ commit, file string }

// finding is a secret gitleaks found in what base..tip adds; lines are the lines it spans ("" for a
// rule on a path alone).
type finding struct {
	where, rule string
	// path is the file it is in ("" = none: a commit message, a file name).
	path  string
	lines []string
}

// key is the same for one secret found by several scans (its rule and lines; its place when it has
// no lines).
func (f finding) key() string {
	if len(f.lines) == 0 {
		return f.rule + "\x00" + f.where
	}
	return f.rule + "\x00" + strings.Join(f.lines, "\n")
}

// gitleaksAdded scans what base..tip adds, as Baton reads it from git objects, gitleaks:allow
// comments ignored:
//   - every added line (merge commits against each parent, every file as text);
//   - the files the run added or changed, as they are at the tip, extracted alone into a directory
//     Baton owns (rules on paths, secrets spread over lines, UTF-16 text decoded);
//   - the commit messages and the paths the run touched.
//
// A finding whose every line is, exactly, already a line of the base's copy of the same file (or of
// the file git says it was renamed from) was there before: gitleaks-existing reports it, it does not
// block. The same lines in any other file are a new copy of the secret, which blocks.
func gitleaksAdded(ctx context.Context, repo, base, tip, cfgDir string) (string, bool) {
	var found []finding
	add := func(fs ...finding) { found = append(found, fs...) }
	fs, err := gitleaksLines(ctx, repo, base, tip, cfgDir)
	if err != nil {
		return err.Error(), false
	}
	add(fs...)
	if fs, err = gitleaksFiles(ctx, repo, base, tip, cfgDir); err != nil {
		return err.Error(), false
	}
	add(fs...)
	if fs, err = gitleaksMeta(ctx, repo, base, tip, cfgDir); err != nil {
		return err.Error(), false
	}
	add(fs...)
	was, err := baseLines(ctx, repo, base, tip, found)
	if err != nil {
		return err.Error(), false
	}
	seen := map[string]bool{}
	var out []string
	for _, f := range found {
		// Exempt first: an exempt finding must not hide the same secret in another file.
		if f.inBase(was) || seen[f.key()] {
			continue
		}
		seen[f.key()] = true
		out = append(out, f.where+": "+f.rule)
	}
	if len(out) == 0 {
		return "", true
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return fmt.Sprintf("%d secrets added by this run (redacted):\n%s", len(out), strings.Join(out, "\n")), false
}

// gitleaksLines scans every line base..tip adds.
func gitleaksLines(ctx context.Context, repo, base, tip, cfgDir string) ([]finding, error) {
	text, where, err := addedLines(ctx, repo, append(append([]string{"log", "-p", "-m", "--format=commit %H"}, diffFlags...), base+".."+tip, "--"))
	if err != nil || len(where) == 0 {
		return nil, err
	}
	leaks, err := runGitleaks(ctx, cfgDir, bytes.NewReader(text), append([]string{"stdin", "--ignore-gitleaks-allow"}, gitleaksArgs(cfgDir)...)...)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(text), "\n")
	var fs []finding
	for _, l := range leaks {
		at := addedLine{}
		if l.StartLine >= 1 && l.StartLine <= len(where) {
			at = where[l.StartLine-1]
		}
		file := strings.TrimSuffix(at.file, "\t") // git ends a header's name that has a space with a tab
		fs = append(fs, finding{where: fmt.Sprintf("%s (commit %s)", file, short(at.commit)), rule: l.RuleID, path: file, lines: span(lines, l)})
	}
	return fs, nil
}

// span is the lines a finding covers (1-based StartLine..EndLine); nil when it names none.
func span(lines []string, l leak) []string {
	end := max(l.EndLine, l.StartLine)
	if l.StartLine < 1 || end > len(lines) {
		return nil
	}
	return slices.Clone(lines[l.StartLine-1 : end])
}

// scanName is the name a repository path is extracted under: gitleaks dir skips whatever is named .git
// (in any case), so such a component gets a suffix.
func scanName(p string) string {
	parts := strings.Split(p, "/")
	for i, c := range parts {
		if strings.EqualFold(c, ".git") {
			parts[i] = c + "~baton"
		}
	}
	return strings.Join(parts, "/")
}

// writeNew writes a file that must not exist: on a disk that ignores case, two paths of the tree can
// be one file, and the second would hide the first from the scan.
func writeNew(dst string, data []byte) error {
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

// gitleaksFiles extracts the tip's copies of the files base..tip added or changed into a directory
// of Baton's and scans them with gitleaks dir. A path git itself would never write (absolute, with
// "..") is an error: the file cannot be extracted, so it cannot be scanned.
func gitleaksFiles(ctx context.Context, repo, base, tip, cfgDir string) ([]finding, error) {
	names, err := scanGit(ctx, repo, "diff", "-z", "--name-only", "--no-renames", "--diff-filter=ACMT", base, tip, "--")
	if err != nil {
		return nil, err
	}
	changed := map[string]bool{}
	for _, n := range strings.Split(names, "\x00") {
		if n != "" {
			changed[n] = true
		}
	}
	if len(changed) == 0 {
		return nil, nil
	}
	blobs, err := treeBlobs(ctx, repo, tip)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "baton-files-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	paths := map[string][]string{}
	byName := map[string]string{} // the name a file is extracted under -> its path in the repository
	var shas []string
	for _, b := range blobs {
		if !changed[b.path] {
			continue
		}
		name := scanName(b.path)
		if !filepath.IsLocal(b.path) || path.Clean(b.path) != b.path || byName[name] != "" {
			return nil, fmt.Errorf("the changed file %q has a path Baton cannot scan", b.path)
		}
		byName[name] = b.path
		if _, ok := paths[b.sha]; !ok {
			shas = append(shas, b.sha)
		}
		paths[b.sha] = append(paths[b.sha], b.path)
	}
	var werr error
	err = readBlobs(ctx, repo, shas, maxScanBytes, func(sha string, data []byte) {
		if data == nil { // over the size limit: its added lines were scanned as text
			return
		}
		if t, ok := utf16Text(data); ok {
			data = t
		}
		for _, p := range paths[sha] {
			dst := filepath.Join(dir, filepath.FromSlash(scanName(p)))
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				werr = err
				return
			}
			if err := writeNew(dst, data); err != nil {
				werr = err
				return
			}
		}
	})
	if err = errors.Join(err, werr); err != nil {
		return nil, err
	}
	leaks, err := runGitleaks(ctx, cfgDir, nil, append(append([]string{"dir", "--ignore-gitleaks-allow"}, gitleaksArgs(cfgDir)...), dir)...)
	if err != nil {
		return nil, err
	}
	var fs []finding
	for _, l := range leaks {
		rel, err := filepath.Rel(dir, l.File)
		file, ok := byName[filepath.ToSlash(rel)]
		if err != nil || !filepath.IsLocal(rel) || !ok {
			return nil, fmt.Errorf("gitleaks reported %q, which is not a file Baton gave it", l.File)
		}
		var lines []string
		if b, err := os.ReadFile(filepath.Join(dir, rel)); err == nil {
			lines = span(strings.Split(string(b), "\n"), l)
		}
		where := file
		if l.StartLine > 0 {
			where = fmt.Sprintf("%s:%d", file, l.StartLine)
		}
		fs = append(fs, finding{where: where, rule: l.RuleID, path: file, lines: lines})
	}
	return fs, nil
}

// gitleaksMeta scans the commit messages of base..tip and the paths its commits touched.
func gitleaksMeta(ctx context.Context, repo, base, tip, cfgDir string) ([]finding, error) {
	msgs, err := scanGit(ctx, repo, "log", "--format=%B", base+".."+tip, "--")
	if err != nil {
		return nil, err
	}
	names, err := scanGit(ctx, repo, "log", "-m", "--no-renames", "--format=", "--name-only", base+".."+tip, "--")
	if err != nil {
		return nil, err
	}
	var fs []finding
	for _, part := range []struct{ what, text string }{{"a commit message", msgs}, {"a file name", names}} {
		if strings.TrimSpace(part.text) == "" {
			continue
		}
		leaks, err := runGitleaks(ctx, cfgDir, strings.NewReader(part.text), append([]string{"stdin", "--ignore-gitleaks-allow"}, gitleaksArgs(cfgDir)...)...)
		if err != nil {
			return nil, err
		}
		for _, l := range leaks {
			fs = append(fs, finding{where: part.what, rule: l.RuleID}) // never in the base's tree
		}
	}
	return fs, nil
}

// baseLines says, for every file with a finding, which lines of its findings the base's copy of that
// file has: the file at the same path and, when git reports base..tip renamed another file to it, that
// file. The base's files are read once, in one git process, however many lines the findings span.
func baseLines(ctx context.Context, repo, base, tip string, found []finding) (map[string]map[string]bool, error) {
	was := map[string]map[string]bool{} // finding path -> its lines that the base has
	want := map[string]bool{}           // every line looked for
	for _, f := range found {
		if f.path == "" {
			continue
		}
		was[f.path] = map[string]bool{}
		for _, l := range f.lines {
			want[l] = true
		}
	}
	if len(was) == 0 {
		return was, nil
	}
	from := map[string][]string{} // base path -> the finding paths it is the earlier copy of
	for p := range was {
		from[p] = []string{p}
	}
	out, err := scanGit(ctx, repo, "diff", "-z", "-M", "--name-status", "--diff-filter=R", base, tip, "--")
	if err != nil {
		return nil, err
	}
	for f := strings.Split(out, "\x00"); len(f) >= 3; f = f[3:] { // R<score>, old path, new path
		if _, ok := was[f[2]]; ok {
			from[f[1]] = append(from[f[1]], f[2])
		}
	}
	blobs, err := treeBlobs(ctx, repo, base)
	if err != nil {
		return nil, err
	}
	bySHA := map[string][]string{}
	var shas []string
	for _, b := range blobs {
		if len(from[b.path]) == 0 {
			continue
		}
		if _, ok := bySHA[b.sha]; !ok {
			shas = append(shas, b.sha)
		}
		bySHA[b.sha] = append(bySHA[b.sha], from[b.path]...)
	}
	err = readBlobs(ctx, repo, shas, maxBaseBytes, func(sha string, data []byte) {
		for _, l := range strings.Split(string(data), "\n") {
			if want[l] {
				for _, p := range bySHA[sha] {
					was[p][l] = true
				}
			}
		}
	})
	return was, err
}

// inBase is true when the finding has lines with text and the base's copy of its file (baseLines) has
// each of them.
func (f finding) inBase(was map[string]map[string]bool) bool {
	text := false
	for _, l := range f.lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		text = true
		if !was[f.path][l] {
			return false
		}
	}
	return text
}

// utf16Text decodes UTF-16 text (a byte order mark, or every second byte zero) to UTF-8.
func utf16Text(b []byte) ([]byte, bool) {
	if len(b) < 4 || len(b)%2 != 0 {
		return nil, false
	}
	le := true
	switch {
	case b[0] == 0xFF && b[1] == 0xFE:
		b = b[2:]
	case b[0] == 0xFE && b[1] == 0xFF:
		b, le = b[2:], false
	default:
		zeroOdd, zeroEven := 0, 0
		for i := 0; i+1 < len(b); i += 2 {
			if b[i] == 0 {
				zeroEven++
			}
			if b[i+1] == 0 {
				zeroOdd++
			}
		}
		half := len(b) / 2
		switch {
		case zeroOdd*10 >= half*9 && zeroEven == 0:
		case zeroEven*10 >= half*9 && zeroOdd == 0:
			le = false
		default:
			return nil, false
		}
	}
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		if le {
			u = append(u, uint16(b[i])|uint16(b[i+1])<<8)
		} else {
			u = append(u, uint16(b[i])<<8|uint16(b[i+1]))
		}
	}
	return []byte(string(utf16.Decode(u))), true
}

// gitleaksBase scans the base's own history; what it finds was there before the run. Its result is
// kept per base commit and gitleaks configuration (the base's history does not change).
func gitleaksBase(ctx context.Context, repo, base, cfgDir string) (string, bool) {
	key, err := existingKey(base, cfgDir)
	if err == nil {
		if r, ok := existingCache.get(key); ok {
			return r.out, r.ok
		}
	}
	abs, err := filepath.Abs(repo)
	if err != nil {
		return err.Error(), false
	}
	leaks, err := runGitleaks(ctx, cfgDir, nil, append(append([]string{"git"}, gitleaksArgs(cfgDir)...), "--log-opts=-m "+base, abs)...)
	if err != nil {
		return err.Error(), false // not kept: a failure is tried again
	}
	r := cachedScan{ok: true}
	if len(leaks) > 0 {
		var lines []string
		for _, l := range leaks {
			lines = append(lines, fmt.Sprintf("%s:%d (commit %s): %s", l.File, l.StartLine, short(l.Commit), l.RuleID))
		}
		r = cachedScan{out: fmt.Sprintf("%d secrets in the history before this run (redacted):\n%s", len(leaks), strings.Join(lines, "\n"))}
	}
	if key != "" {
		existingCache.put(key, r)
	}
	return r.out, r.ok
}

// cachedScan is a kept gitleaks-existing result.
type cachedScan struct {
	out string
	ok  bool
}

// scanCache keeps gitleaks-existing results, at most maxCached (then it starts over).
type scanCache struct {
	mu sync.Mutex
	m  map[string]cachedScan
}

const maxCached = 512

var existingCache = &scanCache{}

func (c *scanCache) get(k string) (cachedScan, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.m[k]
	return r, ok
}

func (c *scanCache) put(k string, r cachedScan) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) >= maxCached {
		c.m = map[string]cachedScan{}
	}
	c.m[k] = r
}

// existingKey is the base commit and a hash of the gitleaks configuration and ignore file in cfgDir.
func existingKey(base, cfgDir string) (string, error) {
	h := sha256.New()
	for _, name := range []string{gitleaksConfig, gitleaksIgnore} {
		b, err := os.ReadFile(filepath.Join(cfgDir, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		fmt.Fprintf(h, "%s %d\n", name, len(b))
		h.Write(b)
	}
	return base + " " + hex.EncodeToString(h.Sum(nil)), nil
}

// addedLines runs git (a log or diff with diffFlags) and returns the added lines, one per line, and
// for each where it came from.
func addedLines(ctx context.Context, repo string, args []string) ([]byte, []addedLine, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
	cmd.Env = scanEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	var text bytes.Buffer
	var where []addedLine
	cur := addedLine{}
	header := false // between a "diff " line and its first hunk: "+++ " names the file there only
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), maxPatchLine)
	for sc.Scan() {
		l := sc.Text()
		switch {
		case strings.HasPrefix(l, "commit "):
			cur.commit, header = strings.TrimPrefix(l, "commit "), false
		case strings.HasPrefix(l, "diff --git ") || strings.HasPrefix(l, "diff --cc ") || strings.HasPrefix(l, "diff --combined "):
			header = true
		case header && strings.HasPrefix(l, "+++ "):
			cur.file = patchPath(strings.TrimPrefix(l, "+++ "))
		case strings.HasPrefix(l, "@@"):
			header = false
		case header:
			// --- a/..., index, mode lines
		case strings.HasPrefix(l, "+"):
			text.WriteString(l[1:])
			text.WriteByte('\n')
			where = append(where, cur)
		}
	}
	scanErr := sc.Err()
	if scanErr != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	switch {
	case scanErr != nil:
		return nil, nil, fmt.Errorf("reading the patch: %w", scanErr)
	case waitErr != nil:
		return nil, nil, fmt.Errorf("git %s: %w: %s", args[0], waitErr, strings.TrimSpace(stderr.String()))
	}
	return text.Bytes(), where, nil
}

// patchPath is the path of a "+++ " header ("" for /dev/null).
func patchPath(h string) string {
	if h == "/dev/null" {
		return ""
	}
	if uq, err := strconv.Unquote(h); err == nil {
		h = uq
	}
	return strings.TrimPrefix(h, "b/")
}

// markersAdded fails when base..tip adds a gate exception: a gitleaks:allow anywhere, a
// baton:allow-tls on a code line, or a changed .gitleaksignore, .gitleaks.toml or .gitattributes.
func markersAdded(ctx context.Context, repo, base, tip string) (string, bool) {
	names, err := scanGit(ctx, repo, "diff", "-z", "--name-only", "--no-renames", base, tip, "--")
	if err != nil {
		return err.Error(), false
	}
	var found []string
	for _, f := range strings.Split(names, "\x00") {
		if slices.Contains([]string{gitleaksIgnore, gitleaksConfig, ".gitattributes"}, path.Base(f)) {
			found = append(found, f+": changes what the scans ignore or how files are read")
		}
	}
	text, where, err := addedLines(ctx, repo, append(append([]string{"diff"}, diffFlags...), base, tip, "--"))
	if err != nil {
		return err.Error(), false
	}
	for i, l := range strings.Split(string(text), "\n") {
		if i >= len(where) {
			break
		}
		f := where[i].file
		if strings.Contains(l, gitleaksAllow) || (strings.Contains(l, tlsAllow) && !tlsSkipFile(f)) {
			found = append(found, f+": "+strings.TrimSpace(l))
		}
	}
	if len(found) == 0 {
		return "", true
	}
	return fmt.Sprintf("this run adds %d gate exceptions; only the owner adds them (remove them, or the owner merges by hand):\n%s",
		len(found), strings.Join(found, "\n")), false
}

// tlsScan is the TLS scan of a tip's blobs against its base.
type tlsScan struct {
	fresh, old []string
	// skipped are files base..tip changed that were too large or binary to scan.
	skipped []string
}

// treeEntry is a blob of a tree.
type treeEntry struct{ path, sha string }

// treeBlobs lists the regular-file blobs of rev (symlinks and submodules are not files).
func treeBlobs(ctx context.Context, repo, rev string) ([]treeEntry, error) {
	out, err := scanGit(ctx, repo, "ls-tree", "-r", "-z", "--full-tree", rev)
	if err != nil {
		return nil, err
	}
	var es []treeEntry
	for _, rec := range strings.Split(out, "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta) // mode type sha
		if len(f) != 3 || f[1] != "blob" || f[0] == "120000" {
			continue
		}
		es = append(es, treeEntry{path: p, sha: f[2]})
	}
	return es, nil
}

// readBlobs streams the blobs shas through one cat-file --batch; fn gets each (nil data when it is
// larger than limit).
func readBlobs(ctx context.Context, repo string, shas []string, limit int, fn func(sha string, data []byte)) error {
	if len(shas) == 0 {
		return nil
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "cat-file", "--batch")
	cmd.Env = scanEnv()
	cmd.Stdin = strings.NewReader(strings.Join(shas, "\n") + "\n")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	r := bufio.NewReader(stdout)
	readErr := func() error {
		for range shas {
			hdr, err := r.ReadString('\n')
			if err != nil {
				return err
			}
			f := strings.Fields(hdr)
			if len(f) != 3 || f[1] != "blob" {
				return fmt.Errorf("cat-file: %q", strings.TrimSpace(hdr))
			}
			n, err := strconv.Atoi(f[2])
			if err != nil {
				return err
			}
			var data []byte
			if n <= limit {
				data = make([]byte, n)
				if _, err := io.ReadFull(r, data); err != nil {
					return err
				}
			} else if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
				return err
			}
			if _, err := r.ReadByte(); err != nil { // the newline after the content
				return err
			}
			fn(f[0], data)
		}
		return nil
	}()
	if readErr != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	switch {
	case readErr != nil:
		return fmt.Errorf("reading blobs: %w", readErr)
	case waitErr != nil:
		return fmt.Errorf("cat-file: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// scanTLS scans the tip's blobs for TLS bypasses and splits them into new ones and those the same
// file had at base (counted per file and trimmed line).
func scanTLS(ctx context.Context, repo, base, tip string) (*tlsScan, error) {
	tipFiles, err := treeBlobs(ctx, repo, tip)
	if err != nil {
		return nil, err
	}
	changedOut, err := scanGit(ctx, repo, "diff", "-z", "--name-only", "--no-renames", base, tip, "--")
	if err != nil {
		return nil, err
	}
	changed := map[string]bool{}
	for _, f := range strings.Split(changedOut, "\x00") {
		changed[f] = true
	}
	byBlob := map[string][]string{} // sha -> paths at tip
	var shas []string
	for _, e := range tipFiles {
		if tlsSkipFile(e.path) {
			continue
		}
		if _, seen := byBlob[e.sha]; !seen {
			shas = append(shas, e.sha)
		}
		byBlob[e.sha] = append(byBlob[e.sha], e.path)
	}
	s := &tlsScan{}
	type hit struct {
		n    int
		line string
	}
	hits := map[string][]hit{}
	err = readBlobs(ctx, repo, shas, maxScanBytes, func(sha string, data []byte) {
		for _, p := range byBlob[sha] {
			if data == nil || bytes.IndexByte(data, 0) >= 0 {
				if changed[p] {
					s.skipped = append(s.skipped, p)
				}
				continue
			}
			for i, l := range strings.Split(string(data), "\n") {
				if tlsMatch(l) {
					hits[p] = append(hits[p], hit{n: i + 1, line: l})
				}
			}
		}
	})
	if err != nil {
		return nil, err
	}
	// The base's copies of the files with hits.
	baseFiles, err := treeBlobs(ctx, repo, base)
	if err != nil {
		return nil, err
	}
	baseSHA := map[string]string{}
	for _, e := range baseFiles {
		if _, ok := hits[e.path]; ok {
			baseSHA[e.path] = e.sha
		}
	}
	counts := map[string]map[string]int{} // path -> trimmed line -> count at base
	var need []string
	pathsOf := map[string][]string{}
	for p, sha := range baseSHA {
		if _, ok := pathsOf[sha]; !ok {
			need = append(need, sha)
		}
		pathsOf[sha] = append(pathsOf[sha], p)
	}
	err = readBlobs(ctx, repo, need, maxScanBytes, func(sha string, data []byte) {
		for _, p := range pathsOf[sha] {
			c := map[string]int{}
			if data != nil {
				for _, l := range strings.Split(string(data), "\n") {
					if tlsMatch(l) {
						c[strings.TrimSpace(l)]++
					}
				}
			}
			counts[p] = c
		}
	})
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(hits))
	for p := range hits {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		c := counts[p]
		for _, h := range hits[p] {
			f := tlsFinding(p, h.n, h.line)
			if key := strings.TrimSpace(h.line); c[key] > 0 {
				c[key]--
				s.old = append(s.old, f)
			} else {
				s.fresh = append(s.fresh, f)
			}
		}
	}
	slices.Sort(s.skipped)
	return s, nil
}

func short(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func lastLines(s string, n int) string {
	ls := strings.Split(strings.TrimSpace(s), "\n")
	if len(ls) > n {
		ls = ls[len(ls)-n:]
	}
	return strings.Join(ls, "\n")
}
