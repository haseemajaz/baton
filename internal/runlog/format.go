package runlog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Kinds of a Line.
const (
	KindText  = "text"  // what the agent said
	KindTool  = "tool"  // a tool call: its name and main argument
	KindError = "error" // an error of the engine or a tool
	KindDone  = "done"  // the run's closing answer
	KindPlain = "plain" // anything else, as printed
)

// Line is one readable entry of a log.
type Line struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// Longest text of an entry, in bytes.
const (
	maxText  = 4000
	maxTool  = 400
	maxError = 1200
	maxPlain = 400
	// maxPerLine bounds the entries of one log line.
	maxPerLine = 40
)

// Notes shown in place of what is left out.
const (
	noteCut     = "(part of this line is not shown)"
	noteLong    = "(a long message is not shown)"
	noteStart   = "(the start of this message is not at hand, so it is not shown)"
	noteBroken  = "(an unfinished line is not shown)"
	noteSkipped = "(a very long log line is not shown)"
)

// entry is a Line before it is masked and cut.
type entry struct {
	kind, text string
	// output is a command's output: its last lines are kept, cut only after it was masked.
	output string
}

// maxOutput bounds what is kept of an entry's output.
const maxOutput = maxError / 2

// line masks and cuts e. The order matters: a control character inside a credential hides it from
// Redact until clean has dropped it, and a cut one no longer looks like one.
func (e entry) line(known []string) Line {
	text := Redact(clean(e.text), known)
	if out := Redact(clean(e.output), known); out != "" {
		text = clip(text, maxOutput) + "\n" + tail(out, maxOutput)
	}
	return Line{e.kind, clip(text, limit(e.kind))}
}

// Format turns a chunk of a log into lines, masked and cut, until their JSON would pass maxBytes.
// next is the offset to go on from. Some engines stream a message in pieces: such a message is
// masked as a whole, so while more of it may come (running) next stays before it. A message whose
// start is out of reach is not shown, its rest could be the second half of a secret.
func Format(c Chunk, known []string, maxBytes int, running bool) (lines []Line, next int64) {
	size, pos, more := 0, 0, running || c.Next < c.Size
	started := map[string]bool{} // messages another event interrupted: a later piece has lost its start
	cut := c.Mid
	for pos < len(c.Data) {
		u := nextUnit(c.Data[pos:])
		if u.streamed {
			cut = cut || started[u.msg]
			switch {
			case u.open && more && cut:
				u.entries = u.entries[1:] // dropped piece by piece; the note comes with its end
			case u.open && more && (pos > 0 || !c.Full):
				return lines, c.Start + int64(pos)
			case u.open && more:
				u.entries[0] = entry{kind: KindPlain, text: noteLong}
			case cut:
				u.entries[0] = entry{kind: KindPlain, text: noteStart}
			}
			if u.msg != "" && !u.done {
				started[u.msg] = true
			}
			cut = false
		}
		got, n := u.lines(known, maxBytes)
		if pos > 0 && size+n > maxBytes {
			return lines, c.Start + int64(pos)
		}
		size += n
		lines, pos = append(lines, got...), pos+u.n
	}
	if c.Long {
		lines = append(lines, Line{KindPlain, noteSkipped})
	}
	return lines, c.Next
}

// unit is what is shown or held back as one: a log line, or all pieces of a streamed message with
// what was printed between them.
type unit struct {
	entries []entry
	n       int // bytes of the log
	// streamed: entries[0] is the message msg; open: no end of it was seen; done: the engine said
	// that it is complete.
	streamed, open, done bool
	msg                  string
}

func nextUnit(data []byte) unit {
	raw, n := firstLine(data)
	p := parse(raw)
	if !p.piece {
		return unit{entries: p.entries, n: n}
	}
	u := unit{streamed: true, msg: p.msg, done: p.done, n: n}
	var text strings.Builder
	text.WriteString(p.text)
	between := p.entries
	for u.open = !u.done; u.open && u.n < len(data); {
		raw, n := firstLine(data[u.n:])
		q := parse(raw)
		if q.ends || (q.piece && q.msg != u.msg) {
			u.open = false
			break
		}
		if q.piece {
			text.WriteString(q.text)
			u.done = q.done
			u.open = !q.done
		}
		between = append(between, q.entries...)
		u.n += n
	}
	u.entries = append([]entry{{kind: KindText, text: text.String()}}, between...)
	return u
}

func firstLine(data []byte) ([]byte, int) {
	n := bytes.IndexByte(data, '\n') + 1
	if n == 0 {
		n = len(data)
	}
	return data[:n], n
}

// lines are the unit's lines and their size as JSON, at most maxBytes; a note says when some are left out.
func (u unit) lines(known []string, maxBytes int) (out []Line, size int) {
	note := Line{KindPlain, noteCut}
	room := maxBytes - jsonSize(note)
	for _, e := range u.entries {
		l := e.line(known)
		if l.Text == "" {
			continue
		}
		n := jsonSize(l)
		if size+n > room || len(out) == maxPerLine {
			return append(out, note), size + jsonSize(note)
		}
		out, size = append(out, l), size+n
	}
	return out, size
}

func jsonSize(l Line) int {
	b, _ := json.Marshal(l)
	return len(b) + 1
}

// midMessage reports whether data goes on with a streamed message that began in before, the log right
// before it. whole says that before is the log from its start; without the message's start in sight
// the answer is yes, so that it is never shown in half.
func midMessage(before, data []byte, whole bool) bool {
	msg, found := "", false
	for len(data) > 0 && !found {
		raw, n := firstLine(data)
		p := parse(raw)
		if p.ends {
			return false
		}
		msg, found, data = p.msg, p.piece, data[n:]
	}
	if !found {
		return false
	}
	if !whole {
		before = before[bytes.IndexByte(before, '\n')+1:]
	}
	interrupted := false
	for len(before) > 0 {
		i := bytes.LastIndexByte(before[:len(before)-1], '\n') + 1
		p := parse(before[i:])
		switch {
		case p.piece:
			return p.msg == msg && !p.done
		case p.ends && msg == "":
			return false // unnamed messages do not go on after another event
		case p.ends:
			interrupted = true
		}
		before = before[:i]
	}
	return !whole && !interrupted
}

func limit(kind string) int {
	switch kind {
	case KindTool:
		return maxTool
	case KindError:
		return maxError
	case KindPlain:
		return maxPlain
	}
	return maxText
}

// ansi are terminal sequences, as bytes or spelled out as an escape inside quoted text.
var ansi = regexp.MustCompile(`(?:\x1b|\\+u001[bB]|\\+x1[bB]|\\+033)(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)?|[ -/]+[0-~])|\x{9b}[0-?]*[ -/]*[@-~]|\x1b[0-Z\\^-~]`)

// clean drops terminal sequences, control characters and characters that show as nothing.
func clean(s string) string {
	s = ansi.ReplaceAllString(strings.ToValidUTF8(s, ""), "")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError) {
			return -1
		}
		return r
	}, s))
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

// event is the union of what the engines print per line (Claude, Codex, Gemini, OpenCode). Fields
// that differ in type between engines stay raw.
type event struct {
	Type     string          `json:"type"`
	Subtype  string          `json:"subtype"`
	Role     string          `json:"role"`
	Delta    bool            `json:"delta"`
	Content  json.RawMessage `json:"content"`
	Message  json.RawMessage `json:"message"`
	Result   json.RawMessage `json:"result"`
	IsError  bool            `json:"is_error"`
	Status   string          `json:"status"`
	Error    json.RawMessage `json:"error"`
	Output   json.RawMessage `json:"output"`
	ToolName string          `json:"tool_name"`
	Params   json.RawMessage `json:"parameters"`
	Item     *codexItem      `json:"item"`
	Part     *openCodePart   `json:"part"`
	// Antigravity names its type "event" and nests the rest under it.
	Event string   `json:"event"`
	Step  *agyStep `json:"step_update"`
}

type block struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	IsError bool            `json:"is_error"`
	Content json.RawMessage `json:"content"`
}

type codexItem struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Command  string          `json:"command"`
	Output   string          `json:"aggregated_output"`
	ExitCode *int            `json:"exit_code"`
	Message  string          `json:"message"`
	Server   string          `json:"server"`
	Tool     string          `json:"tool"`
	Query    string          `json:"query"`
	Args     json.RawMessage `json:"arguments"`
	Error    json.RawMessage `json:"error"`
	Changes  []struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
	} `json:"changes"`
}

type openCodePart struct {
	Text  string `json:"text"`
	Tool  string `json:"tool"`
	State struct {
		Status string          `json:"status"`
		Input  json.RawMessage `json:"input"`
		Error  json.RawMessage `json:"error"`
	} `json:"state"`
}

type agyStep struct {
	Index json.RawMessage `json:"step_index"`
	State string          `json:"state"`
	Type  string          `json:"step_type"`
	Delta string          `json:"text_delta"`
	Tool  string          `json:"tool_name"`
	Info  struct {
		Params json.RawMessage `json:"parameters"`
	} `json:"tool_info"`
}

// quiet are known events that say nothing to a reader.
var quiet = map[string]bool{"system": true, "init": true, "rate_limit_event": true, "stream_event": true, "tool_progress": true,
	"thread.started": true, "turn.started": true, "turn.completed": true, "item.updated": true, "step_start": true, "step_finish": true,
	"reasoning": true}

// parsed is what one log line says.
type parsed struct {
	entries []entry
	// piece: the line is a piece (text) of the streamed message msg; done: its last one.
	piece, done bool
	msg, text   string
	// ends: an event that ends a streamed message. What is printed in between does not.
	ends bool
}

// parse reads one log line. A line that is no known event comes back as printed.
func parse(raw []byte) parsed {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return parsed{}
	}
	plain := parsed{entries: []entry{{kind: KindPlain, text: string(raw)}}}
	i := bytes.IndexByte(raw, '{')
	if i < 0 {
		return plain
	}
	if !json.Valid(raw[i:]) {
		if halfEvent(raw, i) {
			return parsed{entries: []entry{{kind: KindPlain, text: string(raw[:i])}, {kind: KindPlain, text: noteBroken}}}
		}
		return plain
	}
	var ev event
	_ = json.Unmarshal(raw[i:], &ev) // a field of another type stays empty, the rest is read
	plain.entries[0].text = string(raw[:i]) + flat(raw[i:])
	p, ok := known(ev)
	if !ok {
		return plain
	}
	if i > 0 { // a terminal or another process printed before the event on the same line
		p.entries = append([]entry{{kind: KindPlain, text: string(raw[:i])}}, p.entries...)
	}
	return p
}

// halfEvent: raw has the start of an event at i (the run was stopped while it wrote one). It may hold
// half a secret, so it is not shown.
func halfEvent(raw []byte, i int) bool {
	return bytes.HasPrefix(raw[i:], []byte(`{"`)) &&
		(i == 0 || raw[0] == 0x1b || bytes.Contains(raw, []byte(`"type":"`)) || bytes.Contains(raw, []byte(`"event":"`)))
}

// known reads an event of one of the engines; ok is false for any other.
func known(ev event) (p parsed, ok bool) {
	if ev.Event != "" {
		return antigravity(ev)
	}
	says := func(e ...entry) (parsed, bool) { return parsed{entries: e, ends: true}, true }
	switch ev.Type {
	case "assistant", "user":
		return says(claudeMessage(ev)...)
	case "message": // Gemini
		switch {
		case ev.Role != "assistant" && ev.Role != "model":
			return says()
		case ev.Delta:
			return parsed{piece: true, text: text(ev.Content)}, true
		}
		return says(entry{kind: KindText, text: text(ev.Content)})
	case "text":
		if ev.Part != nil {
			return says(entry{kind: KindText, text: ev.Part.Text})
		}
	case "tool_use":
		return says(toolUse(ev)...)
	case "tool_result":
		if ev.Status == "error" {
			return says(entry{kind: KindError, text: first(text(ev.Error), text(ev.Output), "a tool failed")})
		}
		return says()
	case "item.started", "item.completed":
		if ev.Item != nil {
			return says(codex(ev.Type == "item.completed", *ev.Item)...)
		}
	case "error": // may be a warning in the middle of a message
		return parsed{entries: []entry{{kind: KindError, text: first(text(ev.Message), text(ev.Error), ev.Type)}}}, true
	case "turn.failed":
		return says(entry{kind: KindError, text: first(text(ev.Message), text(ev.Error), ev.Type)})
	case "result":
		return says(result(ev)...)
	case "":
		if len(ev.Result) > 0 { // Claude's --output-format json without a type
			return says(result(ev)...)
		}
	}
	return parsed{}, quiet[ev.Type]
}

func result(ev event) []entry {
	if ev.IsError || ev.Status == "error" || strings.HasPrefix(ev.Subtype, "error") {
		return []entry{{kind: KindError, text: first(join(ev.Subtype, text(ev.Result)), text(ev.Error), "the run ended with an error")}}
	}
	return []entry{{kind: KindDone, text: first(text(ev.Result), "Finished.")}}
}

func claudeMessage(ev event) []entry {
	var m struct {
		Content json.RawMessage `json:"content"`
	}
	var blocks []block
	if json.Unmarshal(ev.Message, &m) != nil || json.Unmarshal(m.Content, &blocks) != nil {
		if s := text(m.Content); s != "" && ev.Type == "assistant" {
			return []entry{{kind: KindText, text: s}}
		}
		return nil // a user message in plain text is the prompt
	}
	var out []entry
	for _, b := range blocks {
		switch {
		case b.Type == "text" && ev.Type == "assistant":
			out = append(out, entry{kind: KindText, text: b.Text})
		case b.Type == "tool_use":
			out = append(out, tool(b.Name, b.Input))
		case b.Type == "tool_result" && b.IsError:
			out = append(out, entry{kind: KindError, text: first(text(b.Content), "a tool failed")})
		}
	}
	return out
}

func toolUse(ev event) []entry {
	if ev.Part == nil {
		return []entry{tool(ev.ToolName, ev.Params)}
	}
	out := []entry{tool(ev.Part.Tool, ev.Part.State.Input)}
	if ev.Part.State.Status == "error" {
		out = append(out, entry{kind: KindError, text: first(text(ev.Part.State.Error), "the tool failed")})
	}
	return out
}

func codex(done bool, it codexItem) []entry {
	switch it.Type {
	case "command_execution":
		if !done {
			return []entry{{kind: KindTool, text: join("shell", it.Command)}}
		}
		if it.ExitCode != nil && *it.ExitCode != 0 {
			return []entry{{kind: KindError, text: fmt.Sprintf("exit %d: %s", *it.ExitCode, it.Command), output: it.Output}}
		}
		return nil
	case "agent_message":
		return []entry{{kind: KindText, text: it.Text}}
	case "error":
		return []entry{{kind: KindError, text: it.Message}}
	}
	if !done {
		return nil
	}
	switch it.Type {
	case "file_change":
		var files []string
		for _, c := range it.Changes {
			files = append(files, strings.TrimSpace(c.Kind+" "+c.Path))
		}
		return []entry{{kind: KindTool, text: join("edit", strings.Join(files, ", "))}}
	case "mcp_tool_call":
		out := []entry{tool(strings.Trim(it.Server+"."+it.Tool, "."), it.Args)}
		if e := text(it.Error); e != "" {
			out = append(out, entry{kind: KindError, text: e})
		}
		return out
	case "web_search":
		return []entry{{kind: KindTool, text: join("web search", it.Query)}}
	}
	return nil // reasoning, plan updates
}

func antigravity(ev event) (parsed, bool) {
	switch ev.Event {
	case "init":
		return parsed{}, true
	case "step_update":
		if ev.Step == nil {
			return parsed{}, false
		}
		switch {
		case ev.Step.Type == "agent_response":
			return parsed{piece: true, msg: "step " + string(ev.Step.Index), text: ev.Step.Delta, done: ev.Step.State == "DONE"}, true
		case ev.Step.Type == "tool" && ev.Step.State != "ACTIVE":
			return parsed{entries: []entry{tool(ev.Step.Tool, ev.Step.Info.Params)}, ends: true}, true
		}
		return parsed{}, true
	case "result":
		var r struct {
			Status   string          `json:"status"`
			Response string          `json:"response"`
			Error    json.RawMessage `json:"error"`
		}
		if json.Unmarshal(ev.Result, &r) != nil {
			return parsed{}, false
		}
		e := entry{kind: KindDone, text: first(r.Response, "Finished.")}
		if r.Status != "SUCCESS" {
			e = entry{kind: KindError, text: first(text(r.Error), r.Response, r.Status, "the run ended with an error")}
		}
		return parsed{entries: []entry{e}, ends: true}, true
	}
	return parsed{}, false
}

// tool is a tool call as its name and the argument that says most.
func tool(name string, input json.RawMessage) entry {
	var in map[string]any
	detail := ""
	if json.Unmarshal(input, &in) == nil {
		for _, k := range []string{"command", "file_path", "absolute_path", "filePath", "path", "url", "pattern", "query", "skill", "description", "title"} {
			if v, ok := in[k].(string); ok && v != "" {
				detail = v
				break
			}
		}
	}
	if detail == "" && len(in) > 0 {
		detail = flat(input)
	}
	return entry{kind: KindTool, text: join(first(name, "tool"), detail)}
}

// text reads a string, a list of text blocks or an error object.
func text(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []block
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	var e struct {
		Message string `json:"message"`
		Name    string `json:"name"`
		Data    struct {
			Message string `json:"message"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &e) == nil {
		if m := first(e.Message, e.Data.Message, e.Name); m != "" {
			return m
		}
	}
	return flat(raw)
}

func first(s ...string) string {
	for _, v := range s {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func join(name, detail string) string {
	if strings.TrimSpace(detail) == "" {
		return name
	}
	return strings.TrimPrefix(name+": "+detail, ": ")
}

// flat prints JSON with its strings cleaned: an escape spelled \u001b would survive clean and split a
// credential. Anything that is no JSON comes back as it is.
func flat(raw []byte) string {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if !json.Valid(raw) || d.Decode(&v) != nil {
		return string(raw)
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(cleanStrings(v)) != nil {
		return string(raw)
	}
	return strings.TrimSpace(b.String())
}

func cleanStrings(v any) any {
	switch v := v.(type) {
	case string:
		return clean(v)
	case []any:
		for i := range v {
			v[i] = cleanStrings(v[i])
		}
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			out[clean(k)] = cleanStrings(x)
		}
		return out
	}
	return v
}

// tail keeps whole lines from the end of s.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return "..." + s[i:]
	}
	return "(output not shown)"
}
