package orchestrator

import "testing"

// stripControl is backlog's (T-74 review): a line break other than LF separates words instead of
// gluing them, so "p1\rnow" cannot hide a token or join two words.
func TestStripControlSeparatesLineBreaks(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"a\rb", "a b"},
		{"a\u0085b\u2028c\u2029d", "a b c d"},
		{"x\u202ey\x07z", "xyz"},
		{"keep\nnew\tline", "keep new line"},
	} {
		if got := oneLine(c.in); got != c.want {
			t.Errorf("oneLine(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
