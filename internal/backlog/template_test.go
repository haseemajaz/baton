package backlog

import (
	"os"
	"path/filepath"
	"testing"
)

// public/BACKLOG.md replaces the real backlog in the public export (scripts/export-public.sh): it must
// parse without a problem and show every section.
func TestPublicBacklogTemplateParses(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "public", "BACKLOG.md"))
	if os.IsNotExist(err) {
		t.Skip("public/ overlay is not part of this tree (the public export)")
	}
	if err != nil {
		t.Fatal(err)
	}
	d, problems := Parse(b)
	if len(problems) > 0 {
		t.Fatalf("template has problems: %v", problems)
	}
	got := map[Status]int{}
	for _, it := range d.Items() {
		got[it.Status]++
	}
	for _, st := range AllStatuses {
		if st != InProgress && st != InReview && got[st] == 0 {
			t.Errorf("template shows no item in %q", st.Title())
		}
	}
	if d.Find("D-1") == nil || d.Find("T-1") == nil {
		t.Error("template lacks D-1 or T-1")
	}
}
