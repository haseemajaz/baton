package backlog

import (
	"slices"
	"strings"
	"testing"
	"time"
)

const blankBodySrc = "# Backlog\n\n## Needs decision\n" +
	"- [ ] D-1 Pick a storage backend p1\n" +
	"  Context: we need persistence.\n" +
	"\n" +
	"  Options: (a) sqlite; (b) files.\n" +
	"  Recommendation: (a).\n" +
	"\n" +
	"## Ready\n" +
	"- [ ] T-2 Write docs\n" +
	"  first paragraph\n" +
	"\r\n" +
	"  second paragraph\n" +
	"\n## Done\n"

func TestBlankLineInsideItemBody(t *testing.T) {
	d, probs := Parse([]byte(blankBodySrc))
	if len(probs) != 0 {
		t.Fatalf("problems: %v", probs)
	}
	d1 := d.Find("D-1")
	var keys []string
	for _, n := range d1.Notes {
		keys = append(keys, n.Key)
	}
	if want := []string{KeyContext, KeyOptions, KeyRecommendation}; !slices.Equal(keys, want) {
		t.Fatalf("D-1 notes = %v, want %v", keys, want)
	}
	if got, want := d.Find("T-2").Body, []string{"first paragraph", "", "second paragraph"}; !slices.Equal(got, want) {
		t.Fatalf("T-2 body = %q, want %q", got, want)
	}
	if got := string(d.Bytes()); got != blankBodySrc {
		t.Fatalf("round trip:\n%q\nwant\n%q", got, blankBodySrc)
	}
}

func TestBlankLineBodyTableRoundTrip(t *testing.T) {
	tests := []struct {
		name  string
		src   string
		notes int
		body  []string
	}{
		{"blank then note", "## Ready\n- [ ] T-1 a\n\n  Context: c\n", 1, nil},
		{"two blanks then note", "## Ready\n- [ ] T-1 a\n\n   \n  Context: c\n", 1, nil},
		{"blank between text and note", "## Ready\n- [ ] T-1 a\n  x\n\n  Context: c\n", 1, []string{"x"}},
		{"trailing blank not part of item", "## Ready\n- [ ] T-1 a\n  Context: c\n\n- [ ] T-2 b\n", 1, nil},
		{"blank then unindented text", "## Ready\n- [ ] T-1 a\n  x\n\ntext\n", 0, []string{"x"}},
		{"no final newline", "## Ready\n- [ ] T-1 a\n  x\n\n  y", 0, []string{"x", "", "y"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, probs := Parse([]byte(tt.src))
			if len(probs) != 0 {
				t.Fatalf("problems: %v", probs)
			}
			it := d.Find("T-1")
			if len(it.Notes) != tt.notes || !slices.Equal(it.Body, tt.body) {
				t.Fatalf("notes=%v body=%q", it.Notes, it.Body)
			}
			if got := string(d.Bytes()); got != tt.src {
				t.Fatalf("round trip %q", got)
			}
		})
	}
}

func TestDecideKeepsNotesAfterBlankLine(t *testing.T) {
	d := mustParse(t, []byte(blankBodySrc))
	if err := d.Decide("D-1", "(a)", time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	out := string(d.Bytes())
	wantDone := "## Done\n" +
		"- [x] D-1 Pick a storage backend p1  Decision: (a) (2026-12-19)\n" +
		"  Context: we need persistence.\n" +
		"\n" +
		"  Options: (a) sqlite; (b) files.\n" +
		"  Recommendation: (a).\n"
	if !strings.HasSuffix(out, wantDone) {
		t.Fatalf("output:\n%s", out)
	}
	if !strings.Contains(out, "## Needs decision\n\n## Ready") {
		t.Fatalf("orphans left in Needs decision:\n%s", out)
	}
	d2, probs := Parse([]byte(out))
	if len(probs) != 0 {
		t.Fatalf("problems after decide: %v", probs)
	}
	if n := len(d2.Find("D-1").Notes); n != 4 {
		t.Fatalf("reparsed notes = %d", n)
	}
	if string(d2.Bytes()) != out {
		t.Fatal("second round trip differs")
	}
}

func TestRerenderedBodyKeepsBlankLines(t *testing.T) {
	d := mustParse(t, []byte(blankBodySrc))
	if err := d.SetNote("T-2", KeyContext, "ctx"); err != nil {
		t.Fatal(err)
	}
	out := string(d.Bytes())
	want := "- [ ] T-2 Write docs\n  Context: ctx\n  first paragraph\n\n  second paragraph\n\n## Done\n"
	if !strings.Contains(out, want) {
		t.Fatalf("output:\n%q", out)
	}
	d2 := mustParse(t, []byte(out))
	if got := d2.Find("T-2").Body; !slices.Equal(got, []string{"first paragraph", "", "second paragraph"}) {
		t.Fatalf("reparsed body = %q", got)
	}
	// Trailing blank body lines are not rendered (they would detach from the item).
	d2.Find("T-2").Body = []string{"x", "", ""}
	if got := string(d2.Bytes()); !strings.Contains(got, "  x\n\n## Done\n") || strings.Contains(got, "  x\n\n\n") {
		t.Fatalf("trailing blanks rendered: %q", got)
	}
}

func TestOrphanedNoteLineReported(t *testing.T) {
	src := "## Ready\n- [ ] T-1 a\nloose text\n  Context: orphan\n"
	d, probs := Parse([]byte(src))
	if len(probs) != 1 || probs[0].Line != 4 || !strings.Contains(probs[0].Msg, "not attached") {
		t.Fatalf("problems = %v", probs)
	}
	if string(d.Bytes()) != src {
		t.Fatal("round trip changed orphan")
	}
}
