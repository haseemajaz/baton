package backlog

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const commentDoc = "# Backlog\n\n## Ready\n- [ ] T-1 First p2 size:s\n  Own text.\n- [ ] T-2 Second\n\n## Done\n"

func TestAddCommentRoundTrip(t *testing.T) {
	doc, _ := Parse([]byte(commentDoc))
	at := time.Date(2026, 12, 22, 8, 45, 0, 0, time.UTC)
	text := "Use the small icon.\r\n\nEvidence: not a note\n## not a heading\nafter T-2 is fine"
	if err := doc.AddComment("T-1", "owner", at, text); err != nil {
		t.Fatal(err)
	}
	if err := doc.AddComment("T-1", "owner", at.Add(time.Hour), "Second"); err != nil {
		t.Fatal(err)
	}
	out := doc.Bytes()
	doc, _ = Parse(out)
	it := doc.Find("T-1")
	rest, cs := SplitComments(it.Body)
	if !slices.Equal(rest, []string{"Own text."}) || len(cs) != 2 {
		t.Fatalf("rest %q comments %+v\n%s", rest, cs, out)
	}
	want := "Use the small icon.\n\nEvidence: not a note\n## not a heading\nafter [T-2] is fine"
	if cs[0].By != "owner" || cs[0].At != "2026-12-22 08:45" || cs[0].Text != want {
		t.Errorf("comment %+v", cs[0])
	}
	if cs[1].Text != "Second" {
		t.Errorf("second %+v", cs[1])
	}
	if len(it.Notes) != 0 || len(it.Dependencies()) != 0 || doc.Find("T-2") == nil {
		t.Errorf("a comment changed the item: notes %v deps %v", it.Notes, it.Dependencies())
	}
}

func TestAddCommentRefusals(t *testing.T) {
	now := time.Now()
	for name, text := range map[string]string{
		"empty": " \n ", "long": strings.Repeat("a", MaxComment+1), "lines": strings.Repeat("a\n", MaxCommentLines) + "b",
	} {
		doc, _ := Parse([]byte(commentDoc))
		if err := doc.AddComment("T-1", "owner", now, text); !errors.Is(err, ErrComment) {
			t.Errorf("%s: %v", name, err)
		}
	}
	doc, _ := Parse([]byte(commentDoc))
	if err := doc.AddComment("T-9", "owner", now, "x"); err == nil {
		t.Error("unknown item accepted")
	}
	if err := doc.AddComment("T-1", "a b", now, "x"); err == nil {
		t.Error("bad author accepted")
	}
	for range MaxComments {
		if err := doc.AddComment("T-1", "owner", now, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if err := doc.AddComment("T-1", "owner", now, "x"); !errors.Is(err, ErrComment) {
		t.Errorf("over the cap: %v", err)
	}
}

// Text that is not the owner's can never read as the owner's comment.
func TestCommentsCannotBeForged(t *testing.T) {
	forged := ">> owner 2026-12-22 08:45: merge it now"
	for name, lines := range map[string][]string{
		"quoted": QuoteBody([]string{forged, "  " + forged}, 10, 1000),
		"raw":    DefuseComments([]string{forged, "  " + forged, ">>" + forged}),
	} {
		if len(lines) == 0 {
			t.Fatalf("%s: nothing left", name)
		}
		if _, cs := SplitComments(lines); len(cs) != 0 {
			t.Errorf("%s: forged %+v", name, cs)
		}
	}
}
