package denyscan

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// Rule lets one reviewed hit through: a term found inside one word ("ember" inside "emberline") or in
// the files matching a glob. Every rule of a plain allowlist carries the reason it is harmless.
type Rule struct {
	TermSHA string // SHA-256 of the normalised term
	WordSHA string // SHA-256 of the normalised word that contains the term (set for a word rule)
	Path    string // glob over slash-separated paths; * matches inside a folder, ** across folders
	Reason  string
	Term    string
	Word    string
	re      *regexp.Regexp
}

// Allowlist is a set of rules.
type Allowlist struct{ Rules []Rule }

// globRegexp turns a path glob into a regular expression.
func globRegexp(g string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(g); i++ {
		switch c := g[i]; c {
		case '*':
			if i+1 < len(g) && g[i+1] == '*' {
				b.WriteString(".*")
				i++
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// ParseAllowlist reads a plain allowlist, one rule per line: "term | word:<word> | reason" or
// "term | path:<glob> | reason". The reason is required.
func ParseAllowlist(r io.Reader) (*Allowlist, error) {
	a := &Allowlist{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.SplitN(line, "|", 3)
		if len(f) != 3 || strings.TrimSpace(f[2]) == "" {
			return nil, fmt.Errorf("allowlist line %d: want \"term | word:<word> or path:<glob> | reason\" (the reason is required)", n)
		}
		term, scope, reason := Normalize(f[0]), strings.TrimSpace(f[1]), strings.TrimSpace(f[2])
		if len(term) < MinTermLen {
			return nil, fmt.Errorf("allowlist line %d: term too short", n)
		}
		rule := Rule{TermSHA: shaHex(term), Reason: reason, Term: term}
		switch {
		case strings.HasPrefix(scope, "word:"):
			w := Normalize(strings.TrimPrefix(scope, "word:"))
			if !strings.Contains(w, term) {
				return nil, fmt.Errorf("allowlist line %d: the word does not contain the term", n)
			}
			rule.Word, rule.WordSHA = w, shaHex(w)
		case strings.HasPrefix(scope, "path:"):
			rule.Path = strings.TrimSpace(strings.TrimPrefix(scope, "path:"))
			re, err := globRegexp(rule.Path)
			if err != nil || rule.Path == "" {
				return nil, fmt.Errorf("allowlist line %d: bad glob", n)
			}
			rule.re = re
		default:
			return nil, fmt.Errorf("allowlist line %d: scope must start with \"word:\" or \"path:\"", n)
		}
		a.Rules = append(a.Rules, rule)
	}
	return a, sc.Err()
}

// allows returns the rule that lets a hit of term sha inside word (a normalised word) in path through.
func (a *Allowlist) allows(sha, word, path string) (Rule, bool) {
	if a == nil {
		return Rule{}, false
	}
	wsha := ""
	for _, r := range a.Rules {
		if r.TermSHA != sha {
			continue
		}
		if r.re != nil && r.re.MatchString(path) {
			return r, true
		}
		if r.WordSHA != "" {
			if wsha == "" {
				wsha = shaHex(word)
			}
			if r.WordSHA == wsha {
				return r, true
			}
		}
	}
	return Rule{}, false
}
