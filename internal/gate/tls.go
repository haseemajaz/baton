package gate

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// tlsPatterns flag code that disables TLS certificate verification.
var tlsPatterns = []*regexp.Regexp{
	regexp.MustCompile(`InsecureSkipVerify:\s*true`),
	regexp.MustCompile(`rejectUnauthorized:\s*false`),
	regexp.MustCompile(`-SkipCertificateCheck`), // baton:allow-tls
	regexp.MustCompile(`verify\s*=\s*False`),
	regexp.MustCompile(`CERT_NONE`), // baton:allow-tls
	regexp.MustCompile(`ServerCertificateValidationCallback\s*=\s*\{\s*\$true`),
	regexp.MustCompile(`NODE_TLS_REJECT_UNAUTHORIZED\s*=?\s*['"]?0`),
	regexp.MustCompile(`ssl\._create_unverified_context`),
}

// tlsAllow on a line exempts it.
const tlsAllow = "baton:allow-tls"

const maxScanBytes = 2 << 20

// tlsDocExts are prose files: standards docs name the forbidden patterns.
var tlsDocExts = []string{".md", ".mdx", ".markdown", ".rst", ".adoc", ".txt", ".diff", ".patch"}

func tlsSkipFile(file string) bool {
	return slices.Contains(tlsDocExts, strings.ToLower(path.Ext(file)))
}

func tlsCheck(full bool) Check {
	return Check{Name: "tls", native: func(ctx context.Context, root string) (string, bool) {
		var findings []string
		var err error
		if full {
			findings, err = tlsScanTracked(ctx, root)
		} else {
			findings, err = tlsScanStaged(root)
		}
		if err != nil {
			return err.Error(), false
		}
		if len(findings) == 0 {
			return "", true
		}
		return fmt.Sprintf("%d TLS verification bypasses (add %q to a line to allow it):\n%s",
			len(findings), tlsAllow, strings.Join(findings, "\n")), false
	}}
}

func tlsMatch(line string) bool {
	if strings.Contains(line, tlsAllow) {
		return false
	}
	for _, re := range tlsPatterns {
		if re.MatchString(line) {
			return true
		}
	}
	return false
}

func tlsFinding(file string, n int, line string) string {
	line = strings.TrimSpace(line)
	if len(line) > 120 {
		line = line[:117] + "..."
	}
	return fmt.Sprintf("%s:%d: %s", file, n, line)
}

// tlsScanStaged checks only lines added in the index.
func tlsScanStaged(root string) ([]string, error) {
	diff, err := git(root, "diff", "--cached", "-U0", "--no-color", "--no-ext-diff", "--relative",
		"--src-prefix=a/", "--dst-prefix=b/")
	if err != nil {
		return nil, err
	}
	return tlsScanDiff(diff), nil
}

// tlsScanDiff parses a -U0 unified diff and checks added lines.
func tlsScanDiff(diff string) []string {
	var findings []string
	file := ""
	oldLeft, newLeft, n := 0, 0, 0
	for _, line := range strings.Split(diff, "\n") {
		if oldLeft > 0 || newLeft > 0 {
			switch {
			case strings.HasPrefix(line, "+"):
				newLeft--
				if file != "" && !tlsSkipFile(file) && tlsMatch(line[1:]) {
					findings = append(findings, tlsFinding(file, n, line[1:]))
				}
				n++
			case strings.HasPrefix(line, "-"):
				oldLeft--
			case strings.HasPrefix(line, `\`): // "\ No newline at end of file"
			default:
				oldLeft, newLeft = 0, 0
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "+++ "):
			file = ""
			if p, ok := strings.CutPrefix(line[4:], "b/"); ok {
				file = strings.TrimSuffix(p, "\t")
			}
		case strings.HasPrefix(line, "@@ "):
			oldLeft, newLeft, n = parseHunk(line)
		}
	}
	return findings
}

// parseHunk reads "@@ -a[,b] +c[,d] @@" into old count, new count, new start.
func parseHunk(h string) (oldCount, newCount, newStart int) {
	f := strings.Fields(h)
	if len(f) < 3 {
		return 0, 0, 0
	}
	_, oldCount = hunkRange(strings.TrimPrefix(f[1], "-"))
	newStart, newCount = hunkRange(strings.TrimPrefix(f[2], "+"))
	return oldCount, newCount, newStart
}

func hunkRange(s string) (start, count int) {
	a, b, ok := strings.Cut(s, ",")
	start, _ = strconv.Atoi(a)
	count = 1
	if ok {
		count, _ = strconv.Atoi(b)
	}
	return start, count
}

// tlsScanTracked checks every tracked text file.
func tlsScanTracked(ctx context.Context, root string) ([]string, error) {
	hits, err := tlsHitsTracked(ctx, root)
	findings := make([]string, 0, len(hits))
	for _, h := range hits {
		findings = append(findings, tlsFinding(h.file, h.n, h.line))
	}
	return findings, err
}

// tlsHit is one line that disables TLS verification.
type tlsHit struct {
	file string
	n    int
	line string
}

// tlsSince is the full-mode tls check of a run against base (T-69): it fails on bypass lines whose
// content is not in the same file at base, wherever they moved to; a file with more copies of a line
// than base had has new ones.
func tlsSince(base string) Check {
	return Check{Name: "tls", native: func(ctx context.Context, root string) (string, bool) {
		fresh, _, err := tlsSplit(ctx, root, base)
		if err != nil {
			return err.Error(), false
		}
		if len(fresh) == 0 {
			return "", true
		}
		return fmt.Sprintf("%d TLS verification bypasses added by this run (only the owner allows one, with %q):\n%s",
			len(fresh), tlsAllow, strings.Join(fresh, "\n")), false
	}}
}

// tlsExisting reports the bypass lines that were already in their file at base. It never blocks.
func tlsExisting(base string) Check {
	return Check{Name: "tls" + ExistingSuffix, Existing: true, native: func(ctx context.Context, root string) (string, bool) {
		_, old, err := tlsSplit(ctx, root, base)
		if err != nil {
			return err.Error(), false
		}
		if len(old) == 0 {
			return "", true
		}
		return fmt.Sprintf("%d TLS verification bypasses that were there before this run (add %q to a line to allow it):\n%s",
			len(old), tlsAllow, strings.Join(old, "\n")), false
	}}
}

// tlsSplit scans the tracked files and splits the findings into new ones and those whose line was
// already in the same file at base (compared by content, not line number): per file and line, as
// many as base had are old, the rest new.
func tlsSplit(ctx context.Context, root, base string) (fresh, old []string, err error) {
	hits, err := tlsHitsTracked(ctx, root)
	if err != nil {
		return nil, nil, err
	}
	before := map[string]map[string]int{}
	for _, h := range hits {
		lines, ok := before[h.file]
		if !ok {
			lines = tlsLinesAt(root, base, h.file)
			before[h.file] = lines
		}
		f := tlsFinding(h.file, h.n, h.line)
		if key := strings.TrimSpace(h.line); lines[key] > 0 {
			lines[key]--
			old = append(old, f)
		} else {
			fresh = append(fresh, f)
		}
	}
	return fresh, old, nil
}

// tlsLinesAt counts the trimmed bypass lines of file (relative to root) at rev (none when the file is
// not there).
func tlsLinesAt(root, rev, file string) map[string]int {
	out := map[string]int{}
	body, err := gitHistory(root, "show", rev+":./"+file)
	if err != nil || len(body) > maxScanBytes {
		return out
	}
	for _, l := range strings.Split(body, "\n") {
		if tlsMatch(l) {
			out[strings.TrimSpace(l)]++
		}
	}
	return out
}

// tlsHitsTracked checks every tracked text file.
func tlsHitsTracked(ctx context.Context, root string) ([]tlsHit, error) {
	var findings []tlsHit
	for _, f := range listFiles(root, false) {
		if err := ctx.Err(); err != nil {
			return findings, err
		}
		if tlsSkipFile(f) {
			continue
		}
		p := filepath.Join(root, filepath.FromSlash(f))
		st, err := os.Lstat(p)
		if err != nil || !st.Mode().IsRegular() || st.Size() > maxScanBytes {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil || bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0 {
			continue
		}
		sc := bufio.NewScanner(bytes.NewReader(b))
		sc.Buffer(make([]byte, 0, 64*1024), maxScanBytes)
		for n := 1; sc.Scan(); n++ {
			if tlsMatch(sc.Text()) {
				findings = append(findings, tlsHit{file: f, n: n, line: sc.Text()})
			}
		}
	}
	return findings, nil
}

// TLSAllow marks a line as a reviewed exception to the TLS check.
const TLSAllow = tlsAllow

// TLSLine reports whether a line disables TLS verification (and is not allowed).
func TLSLine(line string) bool { return tlsMatch(line) }

// TLSSkipFile reports whether a file is prose that the TLS check ignores.
func TLSSkipFile(file string) bool { return tlsSkipFile(file) }
