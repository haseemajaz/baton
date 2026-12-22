// Package denyscan finds private terms in a source tree before it is published.
//
// A denylist is a set of terms (names of people, hosts, projects). The terms are matched against a
// normalised form of every line and every path: diacritics folded, lower case, every run of
// characters that are not letters or digits turned into a single "_". A term is normalised the same
// way and matched anywhere in the text, so "Foo-Bar", "foo bar" and "FooBar_" all hit "foo_bar"
// and "šedivý" hits "Sedivy".
//
// A denylist can be held as plain text (the private repository) or as hashes (the public one): the
// scanner then never sees a term, only the SHA-256 of each normalised term and a cheap rolling hash
// that tells it where to look. The hashes hide the terms from a casual reader, not from someone who
// can guess a word; they are not a secret, and a plain list may be given as a repository secret too.
package denyscan

import (
	"strings"
	"unicode"
)

// foldTable maps the Latin letters with diacritics (Latin-1 and Latin Extended-A) to their base letters.
var foldTable = func() map[rune]string {
	m := map[rune]string{}
	for _, row := range []struct{ base, variants string }{
		{"a", "àáâãäåāăąǎ"}, {"c", "çćĉċč"}, {"d", "ďđ"}, {"e", "èéêëēĕėęě"}, {"g", "ĝğġģ"},
		{"h", "ĥħ"}, {"i", "ìíîïĩīĭįı"}, {"j", "ĵ"}, {"k", "ķ"}, {"l", "ĺļľŀł"}, {"n", "ñńņňŉ"},
		{"o", "òóôõöøōŏő"}, {"r", "ŕŗř"}, {"s", "śŝşš"}, {"t", "ţťŧ"}, {"u", "ùúûüũūŭůűų"},
		{"w", "ŵ"}, {"y", "ýÿŷ"}, {"z", "źżž"},
	} {
		for _, r := range row.variants {
			m[r] = row.base
		}
	}
	m['ß'], m['æ'], m['œ'] = "ss", "ae", "oe"
	return m
}()

// Normalize returns the form a term or a line is matched in: folded, lower case, runs of anything but
// letters and digits collapsed into one "_", no leading or trailing "_".
func Normalize(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	sep := false
	for _, r := range s {
		if r >= 0x300 && r <= 0x36f { // a combining accent of decomposed text
			continue
		}
		r = unicode.ToLower(r)
		rep, ok := foldTable[r]
		switch {
		case ok:
		case r < 0x80 && (r >= 'a' && r <= 'z' || r >= '0' && r <= '9'):
			rep = string(r)
		case r >= 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			rep = string(r)
		}
		if rep == "" {
			sep = true
			continue
		}
		if sep && b.Len() > 0 {
			b.WriteByte('_')
		}
		sep = false
		b.WriteString(rep)
	}
	return b.String()
}
