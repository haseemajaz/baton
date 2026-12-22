package denyscan

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Hit is one place a denylist term, or a personal path, was found.
type Hit struct {
	Path   string
	Line   int    // 0: the hit is in the file's path
	Term   string // the term, or "#" + the start of its hash in a redacted scan
	ID     string // "#" + the start of the term's hash (always set for a list hit)
	Reason string // set for an allowlisted hit
}

func (h Hit) String() string {
	loc := h.Path
	if h.Line > 0 {
		loc = fmt.Sprintf("%s:%d", h.Path, h.Line)
	}
	if h.Reason != "" {
		return fmt.Sprintf("%s: %s (allowed: %s)", loc, h.Term, h.Reason)
	}
	return fmt.Sprintf("%s: %s", loc, h.Term)
}

// Result is what a scan found.
type Result struct {
	Files   int
	Binary  int // files with a NUL byte: only their paths are scanned
	Hits    []Hit
	Allowed []Hit
}

// Options of ScanDir.
type Options struct {
	// SkipDirs are folder names (anywhere in the tree) that are not entered.
	SkipDirs []string
	// Redact keeps every list term, allowlist reason and user name out of the result: a hit names its
	// place and the short id of its term only. For a scan whose list is a CI secret and whose output is a
	// public log.
	Redact bool
}

// DefaultSkipDirs are never entered: version control and build output.
var DefaultSkipDirs = []string{".git", "node_modules"}

// integrityRE matches an npm or Go subresource hash: random base64 that would hit short terms by chance.
var integrityRE = regexp.MustCompile(`sha(?:1|256|384|512)-[A-Za-z0-9+/=]{20,}`)

// personalPathRE matches /Users/<name>; neutralUsers are the placeholder names examples and tests use.
var personalPathRE = regexp.MustCompile(`/Users/([A-Za-z0-9._<>$~{}-]+)`)

var neutralUsers = map[string]bool{
	"x": true, "m": true, "you": true, "me": true, "user": true, "username": true, "name": true, "someone": true,
	"example": true, "alice": true, "bob": true, "owner": true, "dev": true, "runner": true,
}

func personalPaths(line string) []string {
	var out []string
	for _, m := range personalPathRE.FindAllStringSubmatch(line, -1) {
		name := m[1]
		if neutralUsers[strings.ToLower(name)] || strings.ContainsAny(name, "<>${}~") {
			continue
		}
		out = append(out, "/Users/"+name)
	}
	return out
}

// ScanText scans one text and calls hit for every finding (line is 1-based; 0 for a path).
func ScanText(d *Denylist, a *Allowlist, path string, line int, text string, hit func(Hit)) {
	text = integrityRE.ReplaceAllString(text, " ")
	norm := Normalize(text)
	for _, m := range d.find(norm) {
		ws := strings.LastIndexByte(norm[:m.start], '_') + 1
		we := len(norm)
		if i := strings.IndexByte(norm[m.end:], '_'); i >= 0 {
			we = m.end + i
		}
		h := Hit{Path: path, Line: line, Term: d.Label(m.sha), ID: termID(m.sha)}
		if r, ok := a.allows(m.sha, norm[ws:we], path); ok {
			h.Reason = r.Reason
			if h.Reason == "" {
				h.Reason = "allowlisted"
			}
		}
		hit(h)
	}
	for _, p := range personalPaths(text) {
		hit(Hit{Path: path, Line: line, Term: "personal path " + p, ID: "personal path"})
	}
}

// ScanDir scans every file name and every text file under root. A hit that an allowlist rule covers is
// reported in Result.Allowed, the rest in Result.Hits (sorted, each place once per term).
func ScanDir(root string, d *Denylist, a *Allowlist, opt Options) (Result, error) {
	var res Result
	skip := map[string]bool{}
	for _, s := range append(append([]string(nil), DefaultSkipDirs...), opt.SkipDirs...) {
		skip[s] = true
	}
	seen := map[string]bool{}
	collect := func(h Hit) {
		if opt.Redact {
			h.Term = h.ID
			if h.Reason != "" {
				h.Reason = "allowlisted"
			}
		}
		key := fmt.Sprintf("%s\x00%d\x00%s", h.Path, h.Line, h.Term)
		if seen[key] {
			return
		}
		seen[key] = true
		if h.Reason != "" {
			res.Allowed = append(res.Allowed, h)
		} else {
			res.Hits = append(res.Hits, h)
		}
	}
	err := filepath.WalkDir(root, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if de.IsDir() {
			if skip[de.Name()] {
				return filepath.SkipDir
			}
			if rel != "." {
				ScanText(d, a, rel, 0, rel, collect)
			}
			return nil
		}
		res.Files++
		ScanText(d, a, rel, 0, rel, collect)
		if !de.Type().IsRegular() {
			return nil
		}
		return scanFile(p, rel, d, a, collect, &res)
	})
	less := func(x []Hit) func(i, j int) bool {
		return func(i, j int) bool {
			if x[i].Path != x[j].Path {
				return x[i].Path < x[j].Path
			}
			if x[i].Line != x[j].Line {
				return x[i].Line < x[j].Line
			}
			return x[i].Term < x[j].Term
		}
	}
	sort.Slice(res.Hits, less(res.Hits))
	sort.Slice(res.Allowed, less(res.Allowed))
	return res, err
}

func scanFile(p, rel string, d *Denylist, a *Allowlist, hit func(Hit), res *Result) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	r := bufio.NewReaderSize(f, 1<<16)
	head, _ := r.Peek(8000)
	if bytes.IndexByte(head, 0) >= 0 {
		res.Binary++
		return nil
	}
	for n := 1; ; n++ {
		line, err := r.ReadString('\n')
		if line != "" {
			ScanText(d, a, rel, n, line, hit)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
