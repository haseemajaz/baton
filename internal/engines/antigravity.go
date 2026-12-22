package engines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// AntigravityRunner runs `agy -p <prompt> --output-format stream-json
// --dangerously-skip-permissions --print-timeout <hard>` (experimental;
// flags from antigravity.google/docs/cli/headless.md). agy -p is reported
// to hang without a TTY (antigravity-cli issues 318 and 76), so by default
// it runs under a pseudo-terminal, killed when it writes nothing for Idle
// and at Hard at the latest.
type AntigravityRunner struct {
	Bin string
	// NoPTY runs it with plain pipes (stdin /dev/null).
	NoPTY bool
	// Idle is the watchdog (0 = DefaultAgyIdle); Hard bounds the run below
	// its size's timeout (0 = DefaultAgyHard).
	Idle, Hard time.Duration
}

// Antigravity's default watchdog and hard timeout.
const (
	DefaultAgyIdle = 10 * time.Minute
	DefaultAgyHard = 60 * time.Minute
)

func (a AntigravityRunner) hard() time.Duration {
	if a.Hard > 0 {
		return a.Hard
	}
	return DefaultAgyHard
}

// Args returns the agy argv after the binary: -p with the prompt first (a
// flag after -p would be taken as the prompt).
func (a AntigravityRunner) Args(s RunSpec) []string {
	args := []string{"-p", s.Prompt, "--output-format", "stream-json", "--dangerously-skip-permissions",
		"--print-timeout", strconv.Itoa(int(a.hard()/time.Second)) + "s"}
	if s.Model != "" {
		args = append(args, "--model", s.Model)
	}
	return args
}

// Run implements Runner.
func (a AntigravityRunner) Run(ctx context.Context, s RunSpec) Result {
	if len(s.Prompt) > maxArgPrompt {
		return Result{Err: fmt.Errorf("antigravity: prompt of %d bytes is too long for -p", len(s.Prompt))}
	}
	s.Env = withPins(isolate(s.Env, Antigravity, "", s.EngineEnv), pins(Antigravity, "", s.Model, s.EngineEnv))
	o := procOpts{noPromptStdin: true, pty: !a.NoPTY, idle: a.Idle, hard: a.hard()}
	if o.idle <= 0 {
		o.idle = DefaultAgyIdle
	}
	p := &agyParser{lastStep: -1}
	tail, readErr, err := streamRun(ctx, s, binOr(a.Bin, "agy"), a.Args(s), o, p.line, p.usage)
	if errors.Is(err, ErrIdle) {
		err = fmt.Errorf("%w (agy -p is known to hang without a usable terminal; README, Engines)", err)
	}
	st := p.result()
	out := Result{Summary: st.Summary, Usage: st.Usage}
	if out.Usage != nil {
		out.Usage.Model = cmpOr(out.Usage.Model, s.Model)
	}
	auth := authRequired(tail) || authRequired(readLogTail(s.LogDir))
	switch {
	case auth && st.Status != "SUCCESS" && !errors.Is(err, ErrCostCap):
		out.Err = fmt.Errorf("antigravity: %w: log in with `agy login` on this machine, or use the Gemini API key mode on the VM", ErrAuth)
		if err != nil {
			out.Err = fmt.Errorf("%w (%w)", out.Err, err)
		}
	case err != nil:
		out.Err = exitWithMeaning(Antigravity, err)
		if st.Error != "" {
			out.Err = fmt.Errorf("%w: %s", out.Err, st.Error)
		}
	case st.Status == "" && readErr != nil:
		out.Err = fmt.Errorf("antigravity: no stream-json result in the output (%w)", readErr)
	case st.Status == "":
		out.Err = errors.New("antigravity: no stream-json result in the output")
	case st.Status != "SUCCESS":
		out.Err = fmt.Errorf("antigravity: %s: %s", strings.ToLower(st.Status), cmpOr(st.Error, "no detail"))
	}
	finishText(s, &out)
	return out
}

// AgyStream is what `agy -p --output-format stream-json` printed.
type AgyStream struct {
	Summary, Status, Error, Conversation string
	Usage                                *Usage
}

// ParseAgyStream reads Antigravity's stream-json: one {"event": E, E: {...}}
// object per line with E init (model), step_update (step_type,
// text_delta, usage) or result (status SUCCESS|ERROR|CANCELED|...,
// response, error, usage). The usage object's field names are not
// documented: the known token names of Gemini and Anthropic are accepted.
// Terminal noise around the JSON (a pseudo-terminal) is skipped.
func ParseAgyStream(b []byte) AgyStream {
	p := &agyParser{lastStep: -1}
	feed(b, p.line)
	return p.result()
}

// agyParser reads Antigravity's stream-json one line at a time.
type agyParser struct {
	st       AgyStream
	cur      boundedText
	lastStep float64
}

func (p *agyParser) usage() *Usage { return p.st.Usage }

func (p *agyParser) line(b []byte) {
	line := jsonLine(b)
	if line == nil {
		return
	}
	var ev map[string]any
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	name := str(ev, "event")
	body, _ := ev[name].(map[string]any)
	if body == nil {
		return
	}
	st := &p.st
	if id := str(body, "conversation_id"); id != "" {
		st.Conversation = id
	}
	switch name {
	case "init":
		if m := str(body, "model"); m != "" {
			st.Usage = usageOr(st.Usage)
			st.Usage.Model = m
		}
	case "step_update":
		if u, ok := body["usage"].(map[string]any); ok {
			readAgyUsage(st, u) // cumulative, when the CLI reports it per step
		}
		if str(body, "step_type") != "agent_response" {
			return
		}
		if idx, _ := body["step_index"].(float64); idx != p.lastStep {
			p.lastStep = idx
			p.cur.Reset()
		}
		p.cur.add(str(body, "text_delta"))
	case "result":
		st.Status = strings.ToUpper(str(body, "status"))
		if e, ok := body["error"].(map[string]any); ok {
			st.Error = cmpOr(str(e, "message"), str(e, "type"))
		} else {
			st.Error = str(body, "error")
		}
		if r := str(body, "response"); r != "" {
			p.cur.Reset()
			p.cur.add(r)
		}
		if u, ok := body["usage"].(map[string]any); ok {
			readAgyUsage(st, u)
		}
	}
}

// readAgyUsage reads a usage object; its field names are not documented,
// the known token names of Gemini and Anthropic are accepted.
func readAgyUsage(st *AgyStream, u map[string]any) {
	model := ""
	if st.Usage != nil {
		model = st.Usage.Model
	}
	st.Usage = &Usage{Model: model,
		Input:     num(u, "input_tokens", "prompt_tokens", "input", "promptTokenCount"),
		Output:    num(u, "output_tokens", "completion_tokens", "output", "candidatesTokenCount"),
		CacheRead: num(u, "cached_tokens", "cache_read_input_tokens", "cached", "cachedContentTokenCount")}
	if st.Usage.CacheRead > 0 && st.Usage.Input >= st.Usage.CacheRead && u["input_tokens"] == nil {
		st.Usage.Input -= st.Usage.CacheRead // Gemini's prompt count includes the cached tokens
	}
}

func (p *agyParser) result() AgyStream {
	st := p.st
	st.Summary = strings.TrimSpace(p.cur.String())
	return st
}
