package dispatch

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The cut first line of a long log may be what the agent read, so nothing in it is a sign of the engine's
// state; the engine's own error after it is.
func TestLogTailOfACutLine(t *testing.T) {
	long := strings.Repeat("a", 2*logTailBytes)
	for log, want := range map[string]string{
		`{"type":"assistant","text":"` + long + ` the test says connection refused"}`:                       "",
		`{"type":"user","message":"` + long + ` overloaded_error in retry.go"}` + "\n":                      "",
		`{"type":"user","message":"` + long + `"}` + "\n" + `{"type":"error","message":"rate_limit_error"}`: TransientRateLimit,
		long + "\n429 too many requests\n":                                                                  TransientRateLimit,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "agent.log"), []byte(log), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := transientKind(errors.New("claude exited with 1"), "", logTail(dir), false); got != want {
			t.Errorf("...%q: %q, want %q", log[len(log)-60:], got, want)
		}
	}
	// A usage limit the agent read about does not stop a retry that is due.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agent.log"), []byte(long+" usage limit reached\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := transientKind(errors.New("API Error: 503 service unavailable"), "", logTail(dir), false); got != TransientAPI {
		t.Errorf("outage behind a cut line: %q", got)
	}
}

// Claude streams what the agent says and reads into its log: a limit named there is not a limit hit.
func TestLimitsInTheAgentsOwnMessagesAreNotLimits(t *testing.T) {
	const phrase = `429 too many requests, usage limit reached`
	for line, want := range map[string]string{
		`{"type":"assistant","message":{"content":[{"type":"text","text":"` + phrase + `"}]}}`:                      "",
		`{"type":"user","message":{"content":[{"type":"tool_result","content":"` + phrase + `"}]}}`:                 "",
		`{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"429 too many requests"}}`: "",
		`{"type":"error","message":"429 too many requests"}`:                                                        TransientRateLimit,
		`429 too many requests`: TransientRateLimit,
	} {
		if got := transientKind(errors.New("claude: tests failed"), "", line+"\n", true); got != want {
			t.Errorf("%s: kind %q, want %q", line, got, want)
		}
	}
	// The plan's limit named by the agent does not hide a real outage.
	line := `{"type":"assistant","message":{"content":[{"type":"text","text":"usage limit reached"}]}}`
	if got := transientKind(errors.New("API Error: 503 service unavailable"), "", line, true); got != TransientAPI {
		t.Errorf("outage behind the agent's text: %q", got)
	}
}
