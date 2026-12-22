package dispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"baton/internal/checkrun"
)

// The agent's own gate (T-70 b): every run gets the command GateTool on its PATH. It runs Baton's
// full gate in the agent's directory with the run's gate inputs (policy, baselines, the base commit's
// gate configuration, the run's base), read-only and without Baton's database or credentials: it is
// `baton check --inputs FILE`, which opens nothing but FILE and the repository. It only tells the
// agent what the real gate will say; Baton still runs its own gate after the run, with its own inputs.
const (
	GateTool       = "baton-gate"
	GateInputsFile = "gate.json"
)

// NoTelemetryEnv switches off the telemetry of the agents and of what they run (T-70 d): Datadog
// tracing, OpenTelemetry SDKs, the general DO_NOT_TRACK convention and Claude Code's telemetry and
// error reporting. Codex has no environment switch for it.
var NoTelemetryEnv = []string{
	"DD_TRACE_ENABLED=false",
	"OTEL_SDK_DISABLED=true",
	"DO_NOT_TRACK=1",
	"DISABLE_TELEMETRY=1",
	"DISABLE_ERROR_REPORTING=1",
	"CLAUDE_CODE_ENABLE_TELEMETRY=0",
}

// WriteGateTool writes dir/GateInputsFile and the script dir/bin/GateTool that runs exe (the baton
// binary) as `check --inputs dir/GateInputsFile`. It returns the bin directory to put on PATH.
func WriteGateTool(dir, exe string, in checkrun.Inputs) (string, error) {
	if !filepath.IsAbs(dir) || !filepath.IsAbs(exe) {
		return "", fmt.Errorf("gate tool: %q and %q must be absolute", dir, exe)
	}
	b, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	inputs := filepath.Join(dir, GateInputsFile)
	if err := os.WriteFile(inputs, b, 0o600); err != nil {
		return "", fmt.Errorf("gate tool: %w", err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		return "", fmt.Errorf("gate tool: %w", err)
	}
	script := "#!/bin/sh\n# Baton's gate for this run (read-only). Usage: " + GateTool + " [path]\n" +
		"exec " + shellQuote(exe) + " check --inputs " + shellQuote(inputs) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, GateTool), []byte(script), 0o700); err != nil {
		return "", fmt.Errorf("gate tool: %w", err)
	}
	return bin, nil
}

// AgentEnv is env for an agent: binDir ("" = none) first on PATH and telemetry off.
func AgentEnv(env []string, binDir string) []string {
	out := make([]string, 0, len(env)+len(NoTelemetryEnv)+1)
	hasPath := false
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok && binDir != "" {
			kv = "PATH=" + binDir + string(os.PathListSeparator) + v
			hasPath = true
		}
		out = append(out, kv)
	}
	if binDir != "" && !hasPath {
		out = append(out, "PATH="+binDir)
	}
	return append(out, NoTelemetryEnv...)
}

// shellQuote quotes s for /bin/sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
