package backlog

import (
	"strings"
	"testing"
)

func TestRemoveTag(t *testing.T) {
	doc, _ := Parse([]byte("# Backlog\n\n## Ready\n- [ ] T-1 Thing #held #prod @agent size:s\n- [ ] T-2 Plain\n"))
	for _, c := range []struct{ id, tag, want string }{
		{"T-1", "held", "- [ ] T-1 Thing #prod @agent size:s"},
		{"T-1", "#held", "- [ ] T-1 Thing #prod @agent size:s"}, // already gone: no error
		{"T-2", "held", "- [ ] T-2 Plain"},
	} {
		if err := doc.RemoveTag(c.id, c.tag); err != nil {
			t.Fatalf("%s %s: %v", c.id, c.tag, err)
		}
		if got := string(doc.Bytes()); !strings.Contains(got, c.want+"\n") || strings.Contains(got, "#held") {
			t.Fatalf("%s %s: %q", c.id, c.tag, got)
		}
	}
	if err := doc.RemoveTag("T-9", "held"); err == nil {
		t.Fatal("unknown item accepted")
	}
}
