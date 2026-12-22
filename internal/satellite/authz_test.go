package satellite

import (
	"errors"
	"testing"

	"baton/internal/backlog"
)

// TestJudgeParsedResult checks the refusal on the re-parsed item without the
// raw-input checks in front: what BACKLOG.md reads back decides.
func TestJudgeParsedResult(t *testing.T) {
	cases := []struct {
		name   string
		it     backlog.Item
		isNew  bool
		refuse bool
	}{
		{"plain new task", backlog.Item{Status: backlog.Ready, Title: "plain", Tags: []string{"deps"}, Owner: "owner"}, true, false},
		{"tab-joined owner in a tag", backlog.Item{Status: backlog.Ready, Title: "harmless", Tags: []string{"x\t@agent"}}, true, true},
		{"tab-joined prod in a tag", backlog.Item{Status: backlog.Ready, Title: "harmless", Tags: []string{"x\t#prod"}}, true, true},
		{"newline in a tag renders as one dashed tag", backlog.Item{Status: backlog.Ready, Title: "harmless", Tags: []string{"x\n#security"}}, true, false},
		{"tab-joined owner in the title", backlog.Item{Status: backlog.Ready, Title: "harmless\t@agent"}, true, true},
		{"owner agent on a new task", backlog.Item{Status: backlog.Ready, Title: "x", Owner: "agent"}, true, true},
		{"existing agent item moved to Ready", backlog.Item{Status: backlog.Ready, Title: "x", Owner: "agent"}, false, true},
		{"existing owner item moved to Ready", backlog.Item{Status: backlog.Ready, Title: "x", Owner: "owner"}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := judge(c.it, c.isNew)
			if c.refuse != errors.Is(err, ErrRefused) {
				t.Fatalf("judge = %v, want refused %v", err, c.refuse)
			}
		})
	}
}
