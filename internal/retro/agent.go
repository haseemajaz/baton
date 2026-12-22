package retro

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/engines"
	"baton/internal/usage"
)

// MaxProposals is how many proposals one retro may file.
const MaxProposals = 3

// AgentTimeout bounds one DefaultAgent run.
const AgentTimeout = 15 * time.Minute

// Proposal is one improvement suggested by the retro agent.
type Proposal struct {
	Title          string `json:"title"`
	Observation    string `json:"observation"`
	ChangeTarget   string `json:"change_target"`
	Diff           string `json:"diff"`
	ExpectedEffect string `json:"expected_effect"`
	Metric         string `json:"metric"`
	RevertIf       string `json:"revert_if"`
	Lesson         string `json:"lesson"`
}

// Output is the agent's parsed answer.
type Output struct {
	Proposals []Proposal `json:"proposals"`
	Lessons   []string   `json:"lessons"`
}

// ErrNoJSON is returned when the agent's answer has no JSON object.
var ErrNoJSON = errors.New("retro: agent answer has no JSON block")

var fenceRE = regexp.MustCompile("(?s)```json[ \t]*\r?\n(.*?)\r?\n?```")

// ParseAgentOutput reads the first ```json block (or the whole text when it is
// a bare JSON object). Proposals without title or diff, or whose diff does not
// parse, are dropped; at most MaxProposals are kept. Malformed JSON is an
// error.
func ParseAgentOutput(text string) (Output, error) {
	raw := ""
	if m := fenceRE.FindStringSubmatch(text); m != nil {
		raw = m[1]
	} else if t := strings.TrimSpace(text); strings.HasPrefix(t, "{") {
		raw = t
	} else {
		return Output{}, ErrNoJSON
	}
	var out Output
	dec := json.NewDecoder(strings.NewReader(raw))
	if err := dec.Decode(&out); err != nil {
		return Output{}, fmt.Errorf("retro: agent JSON: %w", err)
	}
	var keep []Proposal
	for _, p := range out.Proposals {
		p.Title = strings.Join(strings.Fields(p.Title), " ")
		p.Metric = strings.ToLower(strings.TrimSpace(p.Metric))
		if p.Title == "" || strings.TrimSpace(p.Diff) == "" {
			continue
		}
		if _, err := ParseDiff(p.Diff); err != nil {
			continue
		}
		if !strings.HasSuffix(p.Diff, "\n") {
			p.Diff += "\n"
		}
		keep = append(keep, p)
		if len(keep) == MaxProposals {
			break
		}
	}
	out.Proposals = keep
	var lessons []string
	for _, l := range out.Lessons {
		if l = strings.Join(strings.Fields(l), " "); l != "" {
			lessons = append(lessons, l)
		}
	}
	out.Lessons = lessons
	return out, nil
}

// RunAgent asks the retro model (Cfg.Models.Retro) and parses its answer. It
// returns the raw answer too, for the report.
func RunAgent(ctx context.Context, d Deps, prompt string) (Output, string, error) {
	agent := d.Agent
	if agent == nil {
		agent = DefaultAgent
	}
	model := d.Cfg.Models.Retro
	if model == "" {
		model = "opus"
	}
	text, err := agent(ctx, model, prompt)
	if err != nil {
		return Output{}, text, fmt.Errorf("retro agent: %w", err)
	}
	out, err := ParseAgentOutput(text)
	return out, text, err
}

// ClaudeCredential is the credential holding the server role's Claude token.
const ClaudeCredential = "claude-token"

// failExcerptMax bounds the part of claude's JSON result shown in an error.
const failExcerptMax = 200

// DefaultAgent is NewAgent(nil): claude on the user's own login (local and
// satellite roles).
func DefaultAgent(ctx context.Context, model, prompt string) (string, error) {
	return NewAgent(nil)(ctx, model, prompt)
}

// NewAgent returns the real agent: `claude -p --model <model> --output-format
// json --max-turns 1 --tools "" --strict-mcp-config` with the prompt on stdin;
// it returns the JSON's result field. Tools and MCP servers are off:
// everything the model needs is in the prompt, and a tool call (such as the
// brain's session-start call) would use up the single turn.
//
// token nil means the user's own Claude login and the inherited environment
// (local and satellite roles). Otherwise (server role, where user baton has no
// login) token supplies the OAuth token, as the orchestrator's agent gets it:
// in CLAUDE_CODE_OAUTH_TOKEN only, never argv, logs or errors, and with no
// other engine's secrets in the environment. A missing token is an error
// naming the credential.
func NewAgent(token func() (string, error)) func(ctx context.Context, model, prompt string) (string, error) {
	return func(ctx context.Context, model, prompt string) (string, error) {
		env, tok, err := agentEnv(os.Environ(), token)
		if err != nil {
			return "", err
		}
		ctx, cancel := context.WithTimeout(ctx, AgentTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "claude", "-p", "--model", model, "--output-format", "json",
			"--max-turns", "1", "--tools", "", "--strict-mcp-config")
		cmd.Dir = os.TempDir()
		cmd.Stdin = strings.NewReader(prompt)
		cmd.Env = env
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		runErr := cmd.Run()
		var res struct {
			Result  string `json:"result"`
			IsError bool   `json:"is_error"`
			Subtype string `json:"subtype"`
		}
		jerr := json.Unmarshal(stdout.Bytes(), &res)
		if runErr != nil {
			detail := strings.TrimSpace(stderr.String())
			if detail == "" && jerr == nil {
				detail = strings.TrimSpace(res.Subtype + " " + res.Result)
			}
			if detail == "" { // not JSON, or JSON without a reason: say what it printed
				detail = strings.TrimSpace(stdout.String())
			}
			return "", fmt.Errorf("claude -p: %w: %s", runErr, excerpt(detail, tok))
		}
		if jerr != nil {
			return "", fmt.Errorf("claude -p output: %w", jerr)
		}
		if res.IsError {
			return res.Result, fmt.Errorf("claude -p: %s %s", res.Subtype, excerpt(res.Result, tok))
		}
		return res.Result, nil
	}
}

// agentEnv returns the environment of one claude run and the token in it
// (empty without one). Without token func it is base unchanged; with one it
// is base without the service's secrets and without any engine's credential
// or endpoint variable, plus the Claude token.
func agentEnv(base []string, token func() (string, error)) ([]string, string, error) {
	if token == nil {
		return base, "", nil
	}
	tok, err := token()
	if err == nil && tok == "" {
		err = errors.New("empty")
	}
	if err != nil {
		return nil, "", fmt.Errorf("claude token (credential %s; set it with `baton connector set claude`): %w", ClaudeCredential, err)
	}
	env := []string{}
	for _, kv := range engines.AgentEnv(base) {
		if k, _, _ := strings.Cut(kv, "="); !engines.SecretVar(k) {
			env = append(env, kv)
		}
	}
	return append(env, engines.ClaudeTokenEnv+"="+tok), tok, nil
}

// excerpt makes claude's own words fit in one error line: one line, without
// the token, cut to failExcerptMax runes.
func excerpt(s, token string) string {
	if token != "" {
		s = strings.ReplaceAll(s, token, "[redacted]")
	}
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > failExcerptMax {
		s = string(r[:failExcerptMax-1]) + "…"
	}
	return s
}

// DefaultGit runs git in dir and returns its combined output.
func DefaultGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// LoadKit returns the kit files keyed by repo-relative path ("kit/..."), plus
// the workspace AGENTS.md files (keyed by absolute path) that exist. Drafts in
// kit/proposals and Go tests are skipped.
func LoadKit(cfg config.Config) (map[string]string, error) {
	kit := map[string]string{}
	root := filepath.Join(cfg.BatonRepo, "kit")
	err := filepath.WalkDir(root, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if de.IsDir() {
			if de.Name() == "proposals" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(cfg.BatonRepo, p)
		if err != nil {
			return err
		}
		kit[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("retro kit: %w", err)
	}
	for _, r := range cfg.Roots {
		p := filepath.Join(r.Path, "AGENTS.md")
		if b, err := os.ReadFile(p); err == nil {
			kit[p] = string(b)
		}
	}
	return kit, nil
}

// BuildPrompt is the retro prompt: metrics, the top sessions (numbers only),
// the kit file list with word counts and the full text of kit/workflow.md.
func BuildPrompt(m Metrics, top []usage.SessionCost, kit map[string]string) string {
	var b strings.Builder
	b.WriteString("You are baton's weekly retro. Goal: better code and tests from Claude Code and Codex at lower cost. ")
	b.WriteString("Do not call tools; answer in one message.\n\n")
	b.WriteString("## Metrics (7-day windows, newest first; USD is API-equivalent)\n\n")
	b.WriteString("| week | cost_week | done | created | cost_per_done | opus_share | cache_read | avg_context | turns | gate_fail_rate |")
	b.WriteString(" brain_context_share | brain_writes_per_done |\n|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, w := range append([]WeekMetrics{m.WeekMetrics}, m.Prev...) {
		fmt.Fprintf(&b, "| %s | %.2f | %d | %d | %.2f | %.2f | %.2f | %d | %d | %.2f | %.2f | %.2f |\n", w.Week, w.CostUSD, w.Done,
			w.Created, w.CostPerDone, w.OpusShare, w.CacheReadRatio, w.AvgContext, w.Turns, w.GateFailRate,
			w.BrainContextShare, w.BrainWritesPerDone)
	}
	b.WriteString("\nbrain_context_share (sessions that called brain_context) and brain_writes_per_done (brain notes written by ")
	b.WriteString("agents per done item) are higher-is-better; when they drop, agents stopped using the shared brain.\n")
	fmt.Fprintf(&b, "\nDecisions waiting over 7 days: %d.", m.AgedDecisions)
	if len(m.GateFailures) > 0 {
		b.WriteString(" Gate failures this week:")
		for _, k := range sortedKeys(m.GateFailures) {
			fmt.Fprintf(&b, " %s=%d", k, m.GateFailures[k])
		}
		b.WriteString(".")
	}
	b.WriteString("\n\n## Most expensive sessions this week\n\n| tool | model | usd | turns | avg_context | max_context |\n|---|---|---|---|---|---|\n")
	for i, s := range top {
		if i == 5 {
			break
		}
		fmt.Fprintf(&b, "| %s | %s | %.2f | %d | %d | %d |\n", s.Tool, s.Model, s.USD, s.Turns, s.AvgContext, s.MaxContext)
	}
	b.WriteString("\n## Kit files (words)\n\n")
	for _, k := range sortedKeys(kit) {
		fmt.Fprintf(&b, "- %s (%d)\n", k, len(strings.Fields(kit[k])))
	}
	if wf, ok := kit["kit/workflow.md"]; ok {
		b.WriteString("\n## kit/workflow.md\n\n")
		b.WriteString(strings.TrimSpace(wf))
		b.WriteString("\n")
	}
	b.WriteString("\n## Task\n\n")
	fmt.Fprintf(&b, "Propose at most %d changes that the numbers above justify; none is fine. ", MaxProposals)
	b.WriteString("Each diff must be a valid unified diff (---/+++ headers, @@ hunks with exact context) against files in kit/ ")
	b.WriteString("(paths like kit/workflow.md) or the workspace AGENTS.md files listed above (absolute paths); ")
	b.WriteString("use --- /dev/null to create a file. Each proposal names one metric to watch, one of: ")
	b.WriteString(strings.Join(MetricNames, ", "))
	b.WriteString(" (lower is better). Reply with one ```json block only:\n\n")
	b.WriteString("```json\n{\"proposals\":[{\"title\":\"\",\"observation\":\"numbers that motivate it\",\"change_target\":\"kit/... or absolute path\",")
	b.WriteString("\"diff\":\"\",\"expected_effect\":\"\",\"metric\":\"\",\"revert_if\":\"\",\"lesson\":\"\"}],\"lessons\":[\"\"]}\n```\n")
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
