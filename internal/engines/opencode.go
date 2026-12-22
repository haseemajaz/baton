package engines

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// OpenCodeRunner runs `opencode run --format json --auto --pure -m
// provider/model` with the prompt on stdin (opencode reads stdin when it is
// not a terminal; flags verified against opencode 1.18.16 run --help). The
// provider's key comes in EngineEnv.
type OpenCodeRunner struct{ Bin string }

// Args returns the opencode argv after the binary.
func (OpenCodeRunner) Args(s RunSpec) []string {
	args := []string{"run", "--format", "json", "--auto", "--pure"}
	if s.Model != "" {
		args = append(args, "-m", s.Model)
	}
	return args
}

// Run implements Runner.
func (o OpenCodeRunner) Run(ctx context.Context, s RunSpec) Result {
	if s.Model == "" {
		return Result{Err: fmt.Errorf("opencode: no model (want provider/model)")}
	}
	s.Env = withPins(isolate(s.Env, OpenCode, "", s.EngineEnv), pins(OpenCode, "", s.Model, s.EngineEnv))
	p := &openCodeParser{}
	_, readErr, err := streamRun(ctx, s, binOr(o.Bin, "opencode"), o.Args(s), procOpts{}, p.line, p.usage)
	st := p.result()
	out := Result{Summary: st.Summary, Usage: st.Usage}
	if out.Usage != nil {
		out.Usage.Model = s.Model
		out.USD = out.Usage.CostUSD
	}
	switch {
	case err != nil && st.Error != "":
		out.Err = fmt.Errorf("%w: %s", exitWithMeaning(OpenCode, err), st.Error)
	case err != nil:
		out.Err = exitWithMeaning(OpenCode, err)
	case st.Error != "":
		out.Err = fmt.Errorf("opencode: %s", st.Error)
	case !st.Seen && readErr != nil:
		out.Err = fmt.Errorf("opencode: no JSON events in the output (%w)", readErr)
	case !st.Seen:
		out.Err = fmt.Errorf("opencode: no JSON events in the output")
	}
	finishText(s, &out)
	return out
}

// OpenCodeStream is what `opencode run --format json` printed.
type OpenCodeStream struct {
	Summary, Error, Session string
	Usage                   *Usage
	Seen                    bool
}

// ParseOpenCode reads opencode's JSON lines: {"type","timestamp",
// "sessionID", ...}. "text" events carry part.text (the summary is the last
// text after the last tool call), "step_finish" events part.cost and
// part.tokens {input, output, reasoning, cache:{read, write}} (summed over
// steps; reasoning counts as output), "error" events error.data.message or
// error.name. Shapes taken from the opencode 1.18.16 binary and its stored
// step-finish parts (testdata/opencode-run.jsonl).
func ParseOpenCode(b []byte) OpenCodeStream {
	p := &openCodeParser{}
	feed(b, p.line)
	return p.result()
}

// openCodeParser reads opencode's JSON lines one at a time.
type openCodeParser struct {
	st   OpenCodeStream
	last string
}

func (p *openCodeParser) usage() *Usage { return p.st.Usage }

func (p *openCodeParser) line(b []byte) {
	line := jsonLine(b)
	if line == nil {
		return
	}
	var ev struct {
		Type    string `json:"type"`
		Session string `json:"sessionID"`
		Part    struct {
			Text   string  `json:"text"`
			Cost   float64 `json:"cost"`
			Tokens *struct {
				Input     int64 `json:"input"`
				Output    int64 `json:"output"`
				Reasoning int64 `json:"reasoning"`
				Cache     struct {
					Read  int64 `json:"read"`
					Write int64 `json:"write"`
				} `json:"cache"`
			} `json:"tokens"`
		} `json:"part"`
		Error *struct {
			Name string `json:"name"`
			Data struct {
				Message string `json:"message"`
			} `json:"data"`
		} `json:"error"`
	}
	if json.Unmarshal(line, &ev) != nil || ev.Type == "" {
		return
	}
	st := &p.st
	st.Seen = true
	if ev.Session != "" {
		st.Session = ev.Session
	}
	switch ev.Type {
	case "text":
		if t := strings.TrimSpace(ev.Part.Text); t != "" {
			if len(t) > maxSummary {
				t = t[len(t)-maxSummary:]
			}
			p.last = t
		}
	case "step_finish":
		st.Usage = usageOr(st.Usage)
		st.Usage.CostUSD += max(ev.Part.Cost, 0) // an agent's report never lowers the cost
		if t := ev.Part.Tokens; t != nil {
			st.Usage.Input += max(t.Input, 0)
			st.Usage.Output += max(t.Output, 0) + max(t.Reasoning, 0)
			st.Usage.CacheRead += max(t.Cache.Read, 0)
			st.Usage.CacheWrite += max(t.Cache.Write, 0)
		}
	case "error":
		if ev.Error != nil {
			st.Error = cmpOr(ev.Error.Data.Message, ev.Error.Name)
		} else {
			st.Error = "error event"
		}
	}
}

func (p *openCodeParser) result() OpenCodeStream {
	st := p.st
	st.Summary = p.last
	return st
}
