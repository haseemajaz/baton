package denyscan

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// A project folder's name is a term of the denylist: it is a private name wherever it appears. Folder
// names carry copies' suffixes that are not part of the name ("x-backup-2026-12-09-original.tgz",
// "x.baseline-2026-11-09", "x-pre-kit.tgz"); these are cut off.
var folderSuffixRE = regexp.MustCompile(`(?i)(?:[-.]baseline|-backups?|[-_]pre[-_]|[-_]original|\.tgz|\.zip).*$`)

// SkipList names folder names that are not terms (a generic word, this product's own name). One name
// per line, "#" comments; a trailing * matches any rest ("baton*").
type SkipList struct{ exact, prefix []string }

// ParseSkipList reads a skip list.
func ParseSkipList(r io.Reader) (*SkipList, error) {
	s := &SkipList{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if i := strings.Index(line, " #"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if p, ok := strings.CutSuffix(line, "*"); ok {
			s.prefix = append(s.prefix, Normalize(p))
		} else {
			s.exact = append(s.exact, Normalize(line))
		}
	}
	return s, sc.Err()
}

func (s *SkipList) skips(norm string) bool {
	if s == nil {
		return false
	}
	for _, e := range s.exact {
		if e == norm {
			return true
		}
	}
	for _, p := range s.prefix {
		if strings.HasPrefix(norm, p) {
			return true
		}
	}
	return false
}

type registryProject struct {
	Name string
	Path string
}

// ProjectTerms collects the project names of a registry (the JSON of `baton projects --json`; nil for
// none) and the entry names of the given folders, as terms: sorted, unique, normalised, without what
// the skip list names and without names too short to be a term. Of a folder only the sub-folders count.
func ProjectTerms(registry []byte, dirs []string, skip *SkipList) ([]string, error) {
	set := map[string]bool{}
	add := func(name string) {
		name = folderSuffixRE.ReplaceAllString(name, "")
		n := Normalize(name)
		if len(n) >= MinTermLen && len(n) <= maxTermLen && !skip.skips(n) {
			set[n] = true
		}
	}
	if len(registry) > 0 {
		var ps []registryProject
		if err := json.Unmarshal(registry, &ps); err != nil {
			return nil, fmt.Errorf("project registry: %w", err)
		}
		for _, p := range ps {
			// The name and every component of it ("group/app") are names.
			for _, c := range strings.Split(filepath.ToSlash(p.Name), "/") {
				add(c)
			}
		}
	}
	for _, d := range dirs {
		es, err := os.ReadDir(d)
		if err != nil {
			return nil, fmt.Errorf("folder names: %w", err)
		}
		for _, e := range es {
			// Folders only: a loose file (AGENTS.md, an archive of a project that has its own folder) names no project.
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				add(e.Name())
			}
		}
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}
