package telegram

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"baton/internal/restrict"
)

// clip cuts s to at most n runes, adding "…" when it was cut.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimRightFunc(string(r[:n-1]), unicode.IsSpace) + "…"
}

// oneLine collapses whitespace and drops control and format characters.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

// safeTitle is an item title as Telegram and its model may see it: text that mentions a restricted term
// may carry what must not leave Baton for a third party and is replaced by "(hidden)".
func safeTitle(pol restrict.Policy, s string, n int) string {
	if pol.Mentions(s) {
		return "(hidden)"
	}
	return clip(oneLine(s), n)
}
