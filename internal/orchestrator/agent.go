package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// AgentTimeout bounds one model call.
const AgentTimeout = 60 * time.Second

// tokenEnv is the variable Claude Code reads its OAuth token from.
const tokenEnv = "CLAUDE_CODE_OAUTH_TOKEN"

// ClaudeAgent returns the real Agent: `claude -p --model <model> --output-format
// json --max-turns 1 --tools "" --strict-mcp-config --max-budget-usd <cap>` with
// the prompt on stdin, as retro.DefaultAgent does. Tools and MCP servers are
// off, so the model can only answer. token (may be nil) supplies the OAuth
// token for the server role; it goes in the environment, never argv, and a
// failed lookup falls back to the process environment.
func ClaudeAgent(token func() (string, error)) Agent {
	return func(ctx context.Context, model, prompt string, maxUSD float64) (AgentResult, error) {
		ctx, cancel := context.WithTimeout(ctx, AgentTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "claude", "-p", "--model", model, "--output-format", "json",
			"--max-turns", "1", "--tools", "", "--strict-mcp-config",
			"--max-budget-usd", strconv.FormatFloat(maxUSD, 'f', 2, 64))
		cmd.Dir = os.TempDir()
		cmd.Stdin = strings.NewReader(prompt)
		cmd.Env = os.Environ()
		if token != nil {
			if t, err := token(); err == nil && t != "" {
				cmd.Env = append(cmd.Env, tokenEnv+"="+t)
			}
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		runErr := cmd.Run()
		var res struct {
			Result  string  `json:"result"`
			IsError bool    `json:"is_error"`
			Subtype string  `json:"subtype"`
			USD     float64 `json:"total_cost_usd"`
		}
		jerr := json.Unmarshal(stdout.Bytes(), &res)
		out := AgentResult{Text: res.Result, USD: res.USD}
		switch {
		case runErr != nil && jerr != nil:
			return out, fmt.Errorf("claude -p: %w: %s", runErr, clip(oneLine(stderr.String()), 200))
		case jerr != nil:
			return out, fmt.Errorf("claude -p output: %w", jerr)
		case res.IsError:
			return out, fmt.Errorf("claude -p: %s", res.Subtype)
		}
		return out, nil
	}
}
