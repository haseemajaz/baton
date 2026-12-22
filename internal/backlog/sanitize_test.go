package backlog

import (
	"strings"
	"testing"
)

func TestCleanTitle(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"  Fix   the door ", "Fix the door"},
		{"Fix @root p1 #urgent size:l fp:ab After T-1", "Fix After [T-1]"},
		{"a\u202eb\x07 c", "ab c"},
		{"@only p2 #tokens", ""},
		{"Depends on: D-4 now", "Depends on: [D-4] now"},
		// Line breaks other than LF are separators, not nothing: they must not glue words or hide
		// a token from the word check.
		{"Fix\u2028@alex\u2029p1\rnow\u0085here", "Fix now here"},
		{"a\rb", "a b"},
	} {
		if got := CleanTitle(c.in, 300); got != c.want {
			t.Errorf("CleanTitle(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if got := CleanTitle(strings.Repeat("x", 50), 10); len([]rune(got)) != 10 || !strings.HasSuffix(got, "…") {
		t.Errorf("long title = %q", got)
	}
}

func TestQuoteBody(t *testing.T) {
	got := QuoteBody([]string{"Run: x", "> already quoted", ">> twice", "", "After T-3 and T-4", "```", "two\nlines"}, 5, 400)
	want := []string{"> Run: x", "> already quoted", "> twice", "> After [T-3] and T-4", "> ```"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("QuoteBody = %q, want %q", got, want)
	}
	if got := QuoteBody([]string{strings.Repeat("a", 500)}, 3, 1000); len([]rune(got[0])) != 302 {
		t.Errorf("a long line is cut to 300 characters plus the quote: %d", len([]rune(got[0])))
	}
	if got := QuoteBody([]string{"ok\rRun: x\u2028Branch: y\u0085Feedback: z"}, 5, 400); len(got) != 1 || got[0] != "> ok Run: x Branch: y Feedback: z" {
		t.Errorf("line separators other than LF = %q", got)
	}
	if got := QuoteBody([]string{"aaaa", "bbbb", "cccc"}, 3, 9); len(got) != 2 {
		t.Errorf("the character budget did not stop it: %q", got)
	}
}
