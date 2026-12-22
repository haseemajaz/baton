package engines

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// maxArgPrompt bounds a prompt passed on argv (Linux caps one argument at
// 128 KiB). Gemini and Antigravity take the prompt with -p.
const maxArgPrompt = 100 << 10

// ErrAuth marks an engine that refused for want of a login or key.
var ErrAuth = errors.New("authentication required")

// GeminiRunner runs `gemini -p <prompt> --approval-mode=yolo --output-format
// stream-json -m <model>`. The key (GEMINI_API_KEY) or the switch to the
// cached Google login (GOOGLE_GENAI_USE_GCA) comes in EngineEnv.
type GeminiRunner struct{ Bin string }

// Args returns the gemini argv after the binary.
func (GeminiRunner) Args(s RunSpec) []string {
	args := []string{"-p", s.Prompt, "--approval-mode=yolo", "--output-format", "stream-json"}
	if s.Model != "" {
		args = append(args, "-m", s.Model)
	}
	return args
}

// Run implements Runner.
func (g GeminiRunner) Run(ctx context.Context, s RunSpec) Result {
	if len(s.Prompt) > maxArgPrompt {
		return Result{Err: fmt.Errorf("gemini: prompt of %d bytes is too long for -p", len(s.Prompt))}
	}
	s.Env = withPins(isolate(s.Env, Gemini, "", s.EngineEnv), pins(Gemini, "", s.Model, s.EngineEnv))
	p := &geminiParser{}
	tail, readErr, err := streamRun(ctx, s, binOr(g.Bin, "gemini"), g.Args(s), procOpts{noPromptStdin: true}, p.line, p.usage)
	return finishStream(Gemini, s, p.result(), append(tail, readLogTail(s.LogDir)...), readErr, err)
}

// readLogTail returns the end of the run's agent.log (stderr included) for
// error detection.
func readLogTail(dir string) []byte {
	f, err := os.Open(filepath.Join(dir, "agent.log"))
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	const n = 64 << 10
	if fi, err := f.Stat(); err == nil && fi.Size() > n {
		_, _ = f.Seek(fi.Size()-n, io.SeekStart)
	}
	b, _ := io.ReadAll(io.LimitReader(f, n))
	return b
}

// finishStream turns a Gemini-style stream into a Result. out is the tail
// of the output (with the log's) for the login check.
func finishStream(engine string, s RunSpec, st Stream, out []byte, readErr, err error) Result {
	res := Result{Summary: st.Summary, Usage: st.Usage}
	if res.Usage != nil && res.Usage.Model == "" {
		res.Usage.Model = s.Model
	}
	if res.Usage != nil {
		res.USD = res.Usage.CostUSD
	}
	authHint := authRequired(out)
	switch {
	case err != nil && authHint && !errors.Is(err, ErrCostCap):
		res.Err = fmt.Errorf("%s: %w: %w", engine, ErrAuth, err)
	case err != nil:
		res.Err = exitWithMeaning(engine, err)
		if st.Error != "" {
			res.Err = fmt.Errorf("%w: %s", res.Err, st.Error)
		}
	case authHint && st.Status != "success":
		res.Err = fmt.Errorf("%s: %w", engine, ErrAuth)
	case st.Status == "error" || (st.Status == "" && st.Error != ""):
		res.Err = fmt.Errorf("%s: %s", engine, cmpOr(st.Error, "error result"))
	case st.Status == "" && !st.Seen:
		res.Err = fmt.Errorf("%s: no stream-json result in the output", engine)
	case st.Status == "" && readErr != nil:
		res.Err = fmt.Errorf("%s: no stream-json result in the output (%w)", engine, readErr)
	}
	finishText(s, &res)
	return res
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// authRequired reports output that says a login or key is missing.
func authRequired(b []byte) bool {
	l := bytes.ToLower(b)
	for _, s := range []string{"authentication required", "please set an auth method", "not logged in", "login required", "auth timed out"} {
		if bytes.Contains(l, []byte(s)) {
			return true
		}
	}
	return false
}

// Stream is what a Gemini CLI (or Antigravity CLI) stream-json output said.
type Stream struct {
	// Summary is the last assistant message (the text after the last tool
	// call), or all assistant text when there was no tool call after it.
	Summary string
	Usage   *Usage
	// Status is the result event's status ("success", "error"; "" = no
	// result event).
	Status, Error, Session string
	// Seen is true when any event parsed.
	Seen bool
}

// ParseGeminiStream reads stream-json lines. Field names follow Gemini CLI's
// headless docs; where they are not certain the parser accepts the known
// alternatives (see testdata/gemini-*.jsonl) and ignores what it does not
// know. Lines that are not JSON (a terminal's noise) are skipped.
func ParseGeminiStream(b []byte) Stream {
	p := &geminiParser{}
	feed(b, p.line)
	return p.result()
}

// feed hands b's lines to line, as a run's output would.
func feed(b []byte, line func([]byte)) {
	f := &lineFeed{fn: line}
	_, _ = f.Write(b)
	f.close()
}

// geminiParser reads Gemini CLI's stream-json one line at a time.
type geminiParser struct {
	st       Stream
	cur, all boundedText
}

func (p *geminiParser) usage() *Usage { return p.st.Usage }

func (p *geminiParser) line(b []byte) {
	line := jsonLine(b)
	if line == nil {
		return
	}
	var ev map[string]any
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	st := &p.st
	st.Seen = true
	if id := str(ev, "session_id", "sessionId"); id != "" {
		st.Session = id
	}
	switch str(ev, "type") {
	case "init":
		if m := str(ev, "model"); m != "" {
			st.Usage = usageOr(st.Usage)
			st.Usage.Model = m
		}
	case "message":
		if role := str(ev, "role"); role != "assistant" && role != "model" {
			return
		}
		text := content(ev["content"])
		if b, _ := ev["delta"].(bool); !b {
			p.cur.Reset()
		}
		p.cur.add(text)
		p.all.add(text)
	case "tool_use", "tool_result":
		if p.cur.Len() > 0 {
			p.all.add("\n")
		}
		p.cur.Reset()
	case "error":
		if msg := str(ev, "message"); msg != "" && str(ev, "severity") != "warning" {
			st.Error = msg
		}
	case "result":
		st.Status = str(ev, "status")
		if e, ok := ev["error"].(map[string]any); ok {
			st.Error = cmpOr(str(e, "message"), str(e, "type"))
		} else if s := str(ev, "error"); s != "" {
			st.Error = s
		}
		if stats, ok := ev["stats"].(map[string]any); ok {
			st.Usage = usageOr(st.Usage)
			readStats(st.Usage, stats)
		}
		if r := str(ev, "response", "result"); r != "" {
			p.cur.Reset()
			p.cur.add(r)
		}
	}
}

func (p *geminiParser) result() Stream {
	st := p.st
	st.Summary = strings.TrimSpace(p.cur.String())
	if st.Summary == "" {
		st.Summary = strings.TrimSpace(p.all.String())
	}
	return st
}

func usageOr(u *Usage) *Usage {
	if u == nil {
		return &Usage{}
	}
	return u
}

// readStats fills u from a result's stats: flat counters, or a per-model
// map (models.<id>.tokens.{prompt,candidates,cached}) summed when the flat
// ones are missing.
func readStats(u *Usage, stats map[string]any) {
	u.Input = num(stats, "input_tokens", "input", "prompt_tokens", "promptTokenCount")
	u.Output = num(stats, "output_tokens", "output", "candidates_tokens", "candidatesTokenCount")
	u.CacheRead = num(stats, "cached", "cached_tokens", "cache_read", "cachedContentTokenCount")
	if c, ok := stats["cost_usd"].(float64); ok && c > 0 {
		u.CostUSD = c
	}
	models, _ := stats["models"].(map[string]any)
	if u.Input == 0 && u.Output == 0 {
		for _, v := range models {
			m, _ := v.(map[string]any)
			t, _ := m["tokens"].(map[string]any)
			if t == nil {
				t = m
			}
			u.Input += num(t, "input_tokens", "prompt", "input")
			u.Output += num(t, "output_tokens", "candidates", "output")
			u.CacheRead += num(t, "cached", "cached_tokens")
		}
	}
	if u.Model == "" && len(models) == 1 {
		for id := range models {
			u.Model = id
		}
	}
	// Gemini counts cached tokens inside the prompt tokens; the price table
	// prices them apart.
	if u.CacheRead > 0 && u.Input >= u.CacheRead {
		u.Input -= u.CacheRead
	}
}

func str(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func num(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		if f, ok := m[k].(float64); ok {
			return max(int64(f), 0) // an agent's report never lowers a count
		}
	}
	return 0
}

// content reads a message's content: a string or a list of parts with text.
func content(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, p := range c {
			if m, ok := p.(map[string]any); ok {
				b.WriteString(str(m, "text"))
			}
		}
		return b.String()
	}
	return ""
}
