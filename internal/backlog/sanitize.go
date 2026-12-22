package backlog

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Text that does not come from the owner (a model's proposal, a command from another machine) is made
// safe here before it becomes part of an item: BACKLOG.md is parsed by its line shape, so a title that
// carries "@owner" or "p1", or a body line that reads "Run: x" or "After T-3", would change what the
// item means. CleanTitle and QuoteBody are the one implementation, used by Ask on the server and by
// the satellite when it applies an "add" command.

var neutralDepsRe = regexp.MustCompile(`(?i)\b(after|depends(?:\s+on)?)(\s*:?\s*)([DT]-\d+)`)

// NeutralizeDeps defuses "After T-3" and "Depends: T-3": the backlog reads those phrases as
// dependencies, and only code that means it writes them.
func NeutralizeDeps(s string) string { return neutralDepsRe.ReplaceAllString(s, "$1$2[$3]") }

// tokenWord reports whether a title word is one the parser reads as a field of the item line
// (priority, #tag, @owner, size:, fp:).
func tokenWord(w string) bool {
	switch {
	case len(w) == 2 && w[0] == 'p' && w[1] >= '1' && w[1] <= '3':
		return true
	case strings.HasPrefix(w, "#"), strings.HasPrefix(w, "@"):
		return true
	case strings.HasPrefix(w, "size:"), strings.HasPrefix(w, "fp:"):
		return true
	}
	return false
}

// StripControl is stripControl for text other packages clean the same way (the orchestrator's chat).
func StripControl(s string) string { return stripControl(s) }

func stripControl(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\r' || r == '\u0085' || r == '\u2028' || r == '\u2029':
			return ' ' // a line break of another kind separates words; dropping it would glue them
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, s)
}

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimRightFunc(string(r[:n-1]), unicode.IsSpace) + "…"
}

// CleanTitle makes text a safe one-line title of at most max runes: control and format characters
// gone, no backlog tokens (@owner, p1..p3, #tag, size:, fp:), no dependency phrases. "" when
// nothing is left.
func CleanTitle(s string, max int) string {
	var keep []string
	for _, w := range strings.Fields(stripControl(s)) {
		if !tokenWord(w) {
			keep = append(keep, w)
		}
	}
	return clipRunes(NeutralizeDeps(strings.Join(keep, " ")), max)
}

// QuoteBody turns text lines into at most maxLines lines of at most 300 characters, at most
// maxRunes in all, each written as "> text": a quoted line cannot read as a note ("Run:",
// "Evidence:"), a heading, a list item or a code fence, and dependency phrases are defused. Any
// quote marks the text already carries are removed first, so the result is never double-quoted.
func QuoteBody(lines []string, maxLines, maxRunes int) []string {
	var out []string
	total := 0
	for _, raw := range lines {
		for _, l := range strings.Split(stripControl(raw), "\n") {
			l = strings.TrimLeft(strings.Join(strings.Fields(l), " "), "> ")
			if l == "" {
				continue
			}
			l = clipRunes(NeutralizeDeps(l), 300)
			if total += utf8.RuneCountInString(l); total > maxRunes || len(out) == maxLines {
				return out
			}
			out = append(out, "> "+l)
		}
	}
	return out
}
