package orchestrator

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"baton/internal/backlog"
)

// clip cuts s to at most n runes, adding "…" when it was cut.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimRightFunc(string(r[:n-1]), unicode.IsSpace) + "…"
}

// stripControl is the backlog package's: control characters other than newline and tab and Unicode
// format characters (bidi overrides, zero-width) removed, other line breaks (CR, NEL, U+2028, U+2029)
// turned into a space.
func stripControl(s string) string { return backlog.StripControl(s) }

// oneLine collapses all whitespace (and control characters) to single spaces.
func oneLine(s string) string {
	return strings.Join(strings.Fields(stripControl(s)), " ")
}

// cleanTitle is the backlog package's CleanTitle: the satellite applies the same cleaning. It makes model text a safe one-line task title; "" when nothing is left.
func cleanTitle(s string) string { return backlog.CleanTitle(s, MaxTitle) }

// cleanBody turns model text into at most MaxBodyLines short lines. Each is
// later written as a quoted line ("> ..."), so no line can read as a note
// ("Run:", "Evidence:"), a heading or a code fence in BACKLOG.md.
func cleanBody(s string) []string {
	var out []string
	for _, l := range backlog.QuoteBody(strings.Split(s, "\n"), MaxBodyLines, MaxTaskBody) {
		out = append(out, strings.TrimPrefix(l, "> "))
	}
	return out
}

// cleanText keeps newlines but removes control characters and caps the length.
func cleanText(s string, n int) string {
	return clip(strings.TrimSpace(stripControl(s)), n)
}

// czechFold maps the Czech letters with diacritics to ASCII, so a message and
// a note match however they are spelled.
var czechFold = strings.NewReplacer(
	"á", "a", "č", "c", "ď", "d", "é", "e", "ě", "e", "í", "i", "ň", "n", "ó", "o", "ř", "r", "š", "s", "ť", "t",
	"ú", "u", "ů", "u", "ý", "y", "ž", "z",
)

var stopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true, "this": true, "from": true, "into": true,
	"add": true, "make": true, "can": true, "you": true, "please": true, "need": true, "want": true, "new": true,
	"jak": true, "pro": true, "ale": true, "nebo": true, "tak": true, "chci": true, "musim": true, "udelat": true,
	"neco": true, "zkus": true, "podivat": true, "ten": true, "ta": true, "to": true, "se": true, "si": true, "je": true, "na": true, "do": true,
}

// words splits text into lowercase, diacritics-folded words of three letters
// or more, without stop words and duplicates.
func words(s string) []string {
	s = czechFold.Replace(strings.ToLower(s))
	var out []string
	seen := map[string]bool{}
	for _, w := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if utf8.RuneCountInString(w) < 3 || stopwords[w] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}
