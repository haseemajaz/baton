package runlog

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const runID = "r-1700000000-0a1b2c"

func writeLog(t *testing.T, body string) string {
	t.Helper()
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, runID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, runID, FileName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return base
}

func TestReadOffsets(t *testing.T) {
	long := strings.Repeat("x", MaxRaw+100)
	many := strings.Repeat("0123456789\n", MaxRaw/11+500)
	tests := []struct {
		name, log  string
		offset     int64
		running    bool
		data       string
		start, end int64
		long       bool
	}{
		{"from the start", "a\nb\n", 0, true, "a\nb\n", 0, 4, false},
		{"tail of a short log", "a\nb\n", Tail, true, "a\nb\n", 0, 4, false},
		{"only what is new", "a\nb\nc\n", 4, true, "c\n", 4, 6, false},
		{"nothing new", "a\n", 2, true, "", 2, 2, false},
		{"offset past the end", "a\n", 99, true, "", 2, 2, false},
		{"unfinished line waits while running", "a\nhal", 0, true, "a\n", 0, 2, false},
		{"only an unfinished line", "a\nhal", 2, true, "", 2, 2, false},
		{"last line of a finished run", "a\nhal", 2, false, "hal", 2, 5, false},
		{"offset inside a line drops its rest", "abc\nd\n", 1, true, "d\n", 4, 6, false},
		{"a line over the bound is skipped", long + "\nend\n", 0, true, "", MaxRaw, MaxRaw, true},
		{"and its rest too", long + "\nend\n", MaxRaw, true, "end\n", int64(len(long)) + 1, int64(len(long)) + 5, false},
		{"bounded", many, 0, false, many[:MaxRaw/11*11], 0, MaxRaw / 11 * 11, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Read(writeLog(t, tc.log), runID, tc.offset, tc.running)
			if err != nil {
				t.Fatal(err)
			}
			if string(c.Data) != tc.data || c.Start != tc.start || c.Next != tc.end || c.Long != tc.long || c.Size != int64(len(tc.log)) {
				t.Fatalf("got %d bytes, start %d, next %d, size %d, long %v", len(c.Data), c.Start, c.Next, c.Size, c.Long)
			}
		})
	}
	c, err := Read(writeLog(t, many), runID, Tail, false)
	if err != nil || len(c.Data) > MaxRaw || c.Start == 0 || c.Next != int64(len(many)) || !strings.HasPrefix(string(c.Data), "0123456789\n") {
		t.Fatalf("tail: %d bytes from %d to %d (%v)", len(c.Data), c.Start, c.Next, err)
	}
}

func TestReadRefusals(t *testing.T) {
	base := writeLog(t, "secret\n")
	for _, id := range []string{"", ".", "..", "../" + runID, runID + "/..", "r-1", "r-1-xyz", "/etc/passwd", "r-1-a\n", "r-" + strings.Repeat("1", 80) + "-a"} {
		if _, err := Read(base, id, 0, true); !errors.Is(err, ErrBadRequest) {
			t.Errorf("id %q: %v", id, err)
		}
	}
	if _, err := Read(base, runID, -2, true); !errors.Is(err, ErrBadRequest) {
		t.Errorf("offset -2: %v", err)
	}
	for _, b := range []string{base, filepath.Join(base, "absent")} {
		if c, err := Read(b, "r-9-ff", 0, true); err != nil || !c.Missing {
			t.Errorf("absent log: %+v %v", c, err)
		}
	}
}

// Whatever stands in for the log (the agent's side may own the directory) is never followed or opened.
func TestReadFollowsNoLink(t *testing.T) {
	outside := writeLog(t, "outside\n")
	target := filepath.Join(outside, runID)
	tests := map[string]func(base string) error{
		"log is a link out":       func(b string) error { return linkIn(b, filepath.Join(target, FileName)) },
		"log is a link inside":    func(b string) error { return linkIn(b, "summary.md") },
		"run directory is a link": func(b string) error { return os.Symlink(target, filepath.Join(b, runID)) },
		"log is a pipe": func(b string) error {
			if err := os.Mkdir(filepath.Join(b, runID), 0o700); err != nil {
				return err
			}
			return syscall.Mkfifo(filepath.Join(b, runID, FileName), 0o600)
		},
		"log is a directory": func(b string) error { return os.MkdirAll(filepath.Join(b, runID, FileName), 0o700) },
	}
	for name, make := range tests {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			if err := make(base); err != nil {
				t.Fatal(err)
			}
			if c, err := Read(base, runID, 0, false); !errors.Is(err, ErrNotRegular) || len(c.Data) > 0 {
				t.Fatalf("read %q, err %v", c.Data, err)
			}
		})
	}
}

func linkIn(base, to string) error {
	dir := filepath.Join(base, runID)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "summary.md"), []byte("inside\n"), 0o600); err != nil {
		return err
	}
	return os.Symlink(to, filepath.Join(dir, FileName))
}

// whole is a chunk holding all of a log.
func whole(log string) Chunk {
	return Chunk{Data: []byte(log), Next: int64(len(log)), Size: int64(len(log))}
}

func jsonLine(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func joined(lines []Line) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.Text + "\n")
	}
	return b.String()
}

func TestFormatEngines(t *testing.T) {
	tests := []struct {
		name, line string
		want       []Line
	}{
		{"claude text and tool", `{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"hm"},{"type":"text","text":"Reading."},{"type":"tool_use","name":"Bash","input":{"command":"go test ./...","description":"Test"}}]}}`,
			[]Line{{KindText, "Reading."}, {KindTool, "Bash: go test ./..."}}},
		{"claude tool result", `{"type":"user","message":{"content":[{"type":"tool_result","content":"package main"}]}}`, nil},
		{"claude tool error", `{"type":"user","message":{"content":[{"type":"tool_result","is_error":true,"content":[{"type":"text","text":"exit 1"}]}]}}`,
			[]Line{{KindError, "exit 1"}}},
		{"claude prompt", `{"type":"user","message":{"content":"You are working on T-1"}}`, nil},
		{"claude start", `{"type":"system","subtype":"init","tools":["Bash"]}`, nil},
		{"claude result", `{"type":"result","subtype":"success","is_error":false,"result":"Added it."}`, []Line{{KindDone, "Added it."}}},
		{"claude failure", `{"type":"result","subtype":"error_max_turns","is_error":true}`, []Line{{KindError, "error_max_turns"}}},
		{"codex message", `{"type":"item.completed","item":{"type":"agent_message","text":"Done."}}`, []Line{{KindText, "Done."}}},
		{"codex command", `{"type":"item.started","item":{"type":"command_execution","command":"ls"}}`, []Line{{KindTool, "shell: ls"}}},
		{"codex command ok", `{"type":"item.completed","item":{"type":"command_execution","command":"ls","aggregated_output":"a","exit_code":0}}`, nil},
		{"codex command failed", `{"type":"item.completed","item":{"type":"command_execution","command":"make","aggregated_output":"boom","exit_code":2}}`,
			[]Line{{KindError, "exit 2: make\nboom"}}},
		{"codex edit", `{"type":"item.completed","item":{"type":"file_change","changes":[{"path":"a.go","kind":"update"}]}}`, []Line{{KindTool, "edit: update a.go"}}},
		{"codex failure", `{"type":"turn.failed","error":{"message":"stream disconnected"}}`, []Line{{KindError, "stream disconnected"}}},
		{"gemini message", `{"type":"message","role":"assistant","content":"I will read.","delta":true}`, []Line{{KindText, "I will read."}}},
		{"gemini prompt", `{"type":"message","role":"user","content":"You are"}`, nil},
		{"gemini tool", `{"type":"tool_use","tool_name":"read_file","parameters":{"absolute_path":"/work/main.go"}}`, []Line{{KindTool, "read_file: /work/main.go"}}},
		{"gemini error", `{"type":"error","severity":"error","message":"Quota exceeded"}`, []Line{{KindError, "Quota exceeded"}}},
		{"opencode text", `{"type":"text","part":{"type":"text","text":"Look."}}`, []Line{{KindText, "Look."}}},
		{"opencode tool", `{"type":"tool_use","part":{"tool":"bash","state":{"status":"completed","input":{"command":"ls"}}}}`, []Line{{KindTool, "bash: ls"}}},
		{"opencode error", `{"type":"error","error":{"name":"ProviderAuthError","data":{"message":"No auth"}}}`, []Line{{KindError, "No auth"}}},
		{"antigravity text", `{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"Fixed"}}`, []Line{{KindText, "Fixed"}}},
		{"antigravity result", `{"event":"result","result":{"status":"SUCCESS","response":"All good"}}`, []Line{{KindDone, "All good"}}},
		{"plain", "warning: slow disk", []Line{{KindPlain, "warning: slow disk"}}},
		{"unknown event", `{"type":"novel","x":1}`, []Line{{KindPlain, `{"type":"novel","x":1}`}}},
		{"broken json", `{"type":"assis`, []Line{{KindPlain, noteBroken}}},
		{"markup stays text, escapes go", "\x1b[31m<img src=x>\x1b[0m\x07", []Line{{KindPlain, "<img src=x>"}}},
		{"empty", "  ", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, used := Format(whole(tc.line+"\n"), nil, 60<<10, false)
			if used != int64(len(tc.line)+1) || len(got) != len(tc.want) {
				t.Fatalf("used %d, lines %q", used, got)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("line %d = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestFormatBounds(t *testing.T) {
	one := `{"type":"assistant","message":{"content":[{"type":"text","text":"` + strings.Repeat("<", 9000) + `"}]}}` + "\n"
	data := []byte(strings.Repeat(one, 5))
	const limit = 60 << 10
	total, calls := 0, 0
	for len(data) > 0 {
		lines, next := Format(whole(string(data)), nil, limit, false)
		used := int(next)
		size := 0
		for _, l := range lines {
			if len(l.Text) > maxText+3 {
				t.Fatalf("an entry of %d bytes", len(l.Text))
			}
			size += 6 * len(l.Text) // "<" is \u003c in JSON
		}
		if used == 0 || used%len(one) != 0 || size > limit {
			t.Fatalf("used %d, about %d bytes", used, size)
		}
		total, calls, data = total+len(lines), calls+1, data[used:]
	}
	if total != 5 || calls < 2 {
		t.Fatalf("%d lines in %d calls", total, calls)
	}
}

func TestRedact(t *testing.T) {
	pad := strings.Repeat("aB3", 12) // built here so that no scanner takes the test for a leak
	tests := map[string]struct{ in, secret string }{
		"known value":     {"the value is hunter2-hunter2 here", "hunter2-hunter2"},
		"anthropic":       {"key sk-" + "ant-oat01-" + pad, pad},
		"github":          {"push with ghp_" + pad, pad},
		"env dump":        {"FORGEJO_TOKEN=" + pad, pad},
		"json field":      {`{"api_key": "` + pad + `"}`, pad},
		"escaped json":    {`{\"password\":\"` + pad + `\"}`, pad},
		"bearer":          {"Authorization: Bearer " + pad, pad},
		"basic":           {"authorization: Basic " + pad, pad},
		"url login":       {"clone https://owner:" + pad + "@git.example.com/x", pad},
		"private key":     {"-----BEGIN RSA " + "PRIVATE KEY-----\n" + pad + "\n-----END RSA " + "PRIVATE KEY-----", pad},
		"private key cut": {"-----BEGIN " + "PRIVATE KEY-----\n" + pad, pad},
		"jwt":             {"eyJ" + pad + "." + pad + "." + pad, pad},
	}
	for name, tc := range tests {
		got := Redact(tc.in, []string{"hunter2-hunter2", "a", ""})
		if strings.Contains(got, tc.secret) || !strings.Contains(got, mask) {
			t.Errorf("%s: %q", name, got)
		}
	}
	for _, s := range []string{"go test ./... passes", "commit 0123456789abcdef0123456789abcdef01234567", "tokens: 1200", "the password field is empty"} {
		if got := Redact(s, nil); got != s {
			t.Errorf("%q became %q", s, got)
		}
	}
	// Masked before the cut: a token at the boundary does not survive in part.
	lines, _ := Format(whole(strings.Repeat("x", maxPlain-10)+" ghp_"+pad+"\n"), nil, 60<<10, false)
	if len(lines) != 1 || strings.Contains(lines[0].Text, "ghp_") {
		t.Fatalf("cut token: %q", lines)
	}
}

// A control character inside a credential must not hide it: it is masked after clean joined it again.
func TestMaskedAfterClean(t *testing.T) {
	half := strings.Repeat("aB3", 6)
	const stored = "hunter2-hunter2"
	secrets := map[string]string{
		"grep colours":           "ghp_" + half + "\x1b[m\x1b[K" + half,
		"NUL":                    "gh" + "p_" + half + "\x00" + half,
		"zero width":             "gh" + "p_" + half + "\u200b" + half,
		"stored, colour reset":   "hunter2\x1b[0m-hunter2",
		"stored, colour in word": "\x1b[31mhun\x1b[0mter2-hunter2",
	}
	for name, in := range secrets {
		for place, line := range map[string]string{
			"plain":  in + "\n",
			"claude": jsonLine(t, map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "x " + in}}}}),
			"tool": jsonLine(t, map[string]any{"type": "tool_use", "tool_name": "novel",
				"parameters": map[string]any{"other": "x " + in}}),
			"unknown event": jsonLine(t, map[string]any{"type": "novel", "x": in}),
			"failed command": jsonLine(t, map[string]any{"type": "item.completed", "item": map[string]any{
				"type": "command_execution", "command": "cat x", "aggregated_output": in, "exit_code": 1}}),
		} {
			lines, _ := Format(whole(line), []string{stored}, 60<<10, false)
			got := joined(lines)
			if !strings.Contains(got, mask) || strings.Contains(got, half) || strings.Contains(got, "hunter2") {
				t.Errorf("%s in %s: %q", name, place, got)
			}
		}
	}
}

// The end of a command's output is cut only after masking: a key whose header is cut off stays masked.
func TestCommandOutputMaskedBeforeCut(t *testing.T) {
	body := strings.Repeat(strings.Repeat("aB3", 10)+"\n", 60) // lines too short to be known as a key's body
	out := "-----BEGIN RSA " + "PRIVATE KEY-----\n" + body + "-----END RSA " + "PRIVATE KEY-----\nend"
	lines, _ := Format(whole(jsonLine(t, map[string]any{"type": "item.completed", "item": map[string]any{
		"type": "command_execution", "command": "cat key", "aggregated_output": out, "exit_code": 1}})), nil, 60<<10, false)
	if got := joined(lines); strings.Contains(got, "aB3") || !strings.Contains(got, "end") {
		t.Fatalf("%q", got)
	}
}

func TestMasksJSONSpellings(t *testing.T) {
	const secret = `pa"ss\w<o>rd&1`
	quoted := jsonLine(t, map[string]string{"k": secret})
	for name, line := range map[string]string{
		"plain":         "x " + secret + "\n",
		"json in text":  "body: x" + quoted,
		"unknown event": jsonLine(t, map[string]any{"type": "novel", "k": secret}),
		"json in json":  jsonLine(t, map[string]any{"type": "novel", "k": quoted}),
		"tool input":    jsonLine(t, map[string]any{"type": "tool_use", "tool_name": "novel", "parameters": map[string]any{"k": secret}}),
	} {
		lines, _ := Format(whole(line), []string{secret}, 60<<10, false)
		if got := joined(lines); !strings.Contains(got, mask) || strings.Contains(got, "ss") || strings.Contains(got, "rd") {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func gemini(t *testing.T, text string) string {
	return jsonLine(t, map[string]any{"type": "message", "role": "assistant", "content": text, "delta": true})
}

func agy(t *testing.T, step int, text, state string) string {
	return jsonLine(t, map[string]any{"event": "step_update", "step_update": map[string]any{
		"step_type": "agent_response", "step_index": step, "text_delta": text, "state": state}})
}

// follow reads a log as the page does: from offset until nothing more comes.
func follow(t *testing.T, log string, offset int64, running bool) ([]Line, int64) {
	t.Helper()
	base := writeLog(t, log)
	var out []Line
	for range 100 {
		c, err := Read(base, runID, offset, running)
		if err != nil {
			t.Fatal(err)
		}
		lines, next := Format(c, nil, 60<<10, running)
		out = append(out, lines...)
		if next == offset || next >= c.Size {
			return out, next
		}
		offset = next
	}
	t.Fatal("never ends")
	return nil, 0
}

func TestStreamedMessages(t *testing.T) {
	half := strings.Repeat("aB3", 6)
	first, second := "key ghp_"+half, half+" end"
	tool := jsonLine(t, map[string]any{"type": "tool_use", "tool_name": "read_file", "parameters": map[string]any{"path": "a.go"}})
	agyTool := jsonLine(t, map[string]any{"event": "step_update", "step_update": map[string]any{
		"step_type": "tool", "state": "DONE", "tool_name": "ls"}})
	const text = "key *** end"
	for _, tc := range []struct {
		name, log string
		running   bool
		want      []string
		held      bool // next stays before the message
	}{
		{"gemini, complete", gemini(t, first) + gemini(t, second) + tool, true, []string{text, "read_file: a.go"}, false},
		{"gemini, still coming", gemini(t, first), true, nil, true},
		{"gemini, both halves, still coming", gemini(t, first) + gemini(t, second), true, nil, true},
		{"gemini, the run ended", gemini(t, first) + gemini(t, second), false, []string{text}, false},
		{"gemini, a warning in between", gemini(t, first) + "warning: slow\n" + gemini(t, second) + tool, true,
			[]string{text, "warning: slow", "read_file: a.go"}, false},
		{"antigravity, complete", agy(t, 1, first, "ACTIVE") + agy(t, 1, second, "DONE"), true, []string{text}, false},
		{"antigravity, still coming", agy(t, 1, first, "ACTIVE"), true, nil, true},
		{"antigravity, next step", agy(t, 1, first, "ACTIVE") + agy(t, 1, second, "ACTIVE") + agy(t, 2, "Next", "DONE"), true, []string{text, "Next"}, false},
		{"antigravity, interrupted by a tool", agy(t, 1, first, "ACTIVE") + agyTool + agy(t, 1, second, "DONE"), true,
			[]string{"key " + "ghp_" + half, "ls", noteStart}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines, next := follow(t, tc.log, 0, tc.running)
			if got := joined(lines); strings.TrimSpace(got) != strings.Join(tc.want, "\n") {
				t.Fatalf("got %q", got)
			}
			if want := int64(len(tc.log)); (tc.held && next != 0) || (!tc.held && next != want) {
				t.Fatalf("next %d of %d", next, want)
			}
		})
	}
}

// A message in more pieces than one read holds is never shown in half, and the log goes on after it.
func TestStreamedMessageOverTheBound(t *testing.T) {
	half := strings.Repeat("aB3", 6)
	filler := strings.Repeat(gemini(t, strings.Repeat("word ", 200)), 2*MaxRaw/1000)
	tool := jsonLine(t, map[string]any{"type": "tool_use", "tool_name": "read_file", "parameters": map[string]any{"path": "a.go"}})
	log := gemini(t, "ghp_"+half) + gemini(t, half) + filler + gemini(t, "ghp_"+half) + gemini(t, half) + tool
	for _, running := range []bool{true, false} {
		for _, offset := range []int64{0, int64(len(gemini(t, "ghp_"+half))), Tail} {
			lines, _ := follow(t, log, offset, running)
			got := joined(lines)
			if strings.Contains(got, half) || strings.Contains(got, "word") || !strings.Contains(got, noteStart) || !strings.HasSuffix(got, "read_file: a.go\n") {
				t.Errorf("running %v, offset %d: %.300q", running, offset, got)
			}
		}
	}
}

func TestLeftOutPartsAreSaid(t *testing.T) {
	message := func(n, size int) string {
		var blocks []any
		for range n {
			blocks = append(blocks, map[string]any{"type": "text", "text": strings.Repeat("<", size)})
		}
		return jsonLine(t, map[string]any{"type": "assistant", "message": map[string]any{"content": blocks}})
	}
	for _, tc := range []struct {
		name    string
		n, size int
		note    bool
	}{{"at the limit", maxPerLine, 5, false}, {"too many entries", maxPerLine + 1, 5, true}, {"too many bytes", 10, 3000, true}} {
		lines, _ := Format(whole(message(tc.n, tc.size)), nil, 60<<10, false)
		size := 0
		for _, l := range lines {
			size += jsonSize(l)
		}
		if got := lines[len(lines)-1].Text == noteCut; got != tc.note || size > 60<<10 {
			t.Errorf("%s: note %v, %d lines, %d bytes", tc.name, got, len(lines), size)
		}
	}
}
