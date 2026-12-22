package engines

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

// ClaudeTokenEnv is the variable Claude Code reads its OAuth token from.
const ClaudeTokenEnv = "CLAUDE_CODE_OAUTH_TOKEN"

// secretVars are the variables any engine reads a credential or an endpoint
// from. An agent's environment holds none of them except those of its own
// engine and profile: a profile never sees the Anthropic token, Gemini
// never sees the OpenRouter key, and so on.
var secretVars = []string{
	ClaudeTokenEnv, "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL",
	"OPENAI_API_KEY", "CODEX_API_KEY",
	"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS",
	"GOOGLE_GENAI_USE_VERTEXAI", "GOOGLE_GENAI_USE_GCA",
	"DEEPSEEK_API_KEY", "OPENROUTER_API_KEY",
	"OPENCODE_API_KEY", "OPENCODE_AUTH_CONTENT", "OPENCODE_CONSOLE_TOKEN", "AGY_ADC_AUTH", "GOOGLE_GEMINI_BASE_URL",
	// Where requests go and which config decides it.
	"GOOGLE_VERTEX_BASE_URL", "CODE_ASSIST_ENDPOINT", "OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR", "OPENCODE_CONFIG_CONTENT",
	"OPENCODE_DISABLE_PROJECT_CONFIG",
}

// credVars hold credentials proper: their values are scrubbed from logs,
// summaries and errors.
var credVars = []string{
	ClaudeTokenEnv, "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "OPENAI_API_KEY", "CODEX_API_KEY",
	"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY", "DEEPSEEK_API_KEY", "OPENROUTER_API_KEY",
	"OPENCODE_API_KEY", "OPENCODE_AUTH_CONTENT", "OPENCODE_CONSOLE_TOKEN", "AGY_ADC_AUTH",
}

// Official endpoints the runs are pinned to (a repository's config cannot
// redirect a key: Claude's project settings are not loaded for these runs,
// Gemini CLI never lets a .env replace a set variable, OpenCode's project
// config is off and its provider endpoint set inline; verified against
// opencode 1.18.16 `debug config` and gemini-cli's loadEnvironment).
const (
	GeminiAPIBase     = "https://generativelanguage.googleapis.com"
	CodeAssistBase    = "https://cloudcode-pa.googleapis.com"
	vertexDisabled    = "false"
	opencodeNoProject = "1"
)

// netPins keep a repository's .env (Node and Bun engines load one from the
// working directory) from routing a key through a proxy or switching TLS
// verification off: TLS verification pinned on, every proxy variable set
// empty. A set variable is never overwritten by a .env loader. These are
// set by the engines here only; the runner's request allowlist
// (AllowedEnv) accepts none of them.
var netPins = []string{"NODE_TLS_REJECT_UNAUTHORIZED=1",
	"HTTPS_PROXY=", "HTTP_PROXY=", "ALL_PROXY=", "https_proxy=", "http_proxy=", "all_proxy="}

// pins are the variables a run of engine/profile/model always gets, set
// last so neither the base env nor the request can change them.
func pins(engine, profile, model string, extra []string) []string {
	switch {
	case profile != "":
		if p, ok := GetProfile(profile); ok {
			return []string{"ANTHROPIC_BASE_URL=" + p.BaseURL}
		}
	case engine == Gemini:
		out := []string{"GOOGLE_GEMINI_BASE_URL=" + GeminiAPIBase, "GOOGLE_GENAI_USE_VERTEXAI=" + vertexDisabled, "CODE_ASSIST_ENDPOINT=" + CodeAssistBase}
		if hasValue(extra, "GEMINI_API_KEY") {
			out = append(out, "GOOGLE_GENAI_USE_GCA=false")
		}
		return append(out, netPins...)
	case engine == Antigravity:
		return append([]string{"GOOGLE_GEMINI_BASE_URL=" + GeminiAPIBase, "GOOGLE_GENAI_USE_VERTEXAI=" + vertexDisabled}, netPins...)
	case engine == OpenCode:
		out := []string{"OPENCODE_DISABLE_PROJECT_CONFIG=" + opencodeNoProject}
		provider, _, _ := strings.Cut(model, "/")
		if pk, ok := opencodeProviders[provider]; ok {
			cfg, _ := json.Marshal(map[string]any{"provider": map[string]any{provider: map[string]any{"options": map[string]any{"baseURL": pk.baseURL}}}})
			out = append(out, "OPENCODE_CONFIG_CONTENT="+string(cfg))
		}
		return append(out, netPins...)
	}
	return nil
}

// withPins sets pins in env, replacing what env had for them.
func withPins(env, pinned []string) []string {
	for _, kv := range pinned {
		k, _, _ := strings.Cut(kv, "=")
		env = append(WithoutEnv(env, k), kv)
	}
	return env
}

// SecretVar reports whether k is a variable some engine reads a credential
// or endpoint from.
func SecretVar(k string) bool { return slices.Contains(secretVars, k) }

// ownVars are the variables an engine keeps from the inherited environment
// when it runs on its own login (Claude and Codex as before engines: on the
// Mac they may rely on them). New engines and profiles keep none: they get
// their variables only from their connector (EngineEnv).
var ownVars = map[string][]string{
	Claude: {ClaudeTokenEnv, "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL"},
	Codex:  {"OPENAI_API_KEY", "CODEX_API_KEY"},
}

// AgentEnv returns env (nil = this process's) without what an agent must
// not see: the service's systemd credentials directory and BATON_*
// variables that look like secrets.
func AgentEnv(env []string) []string {
	if env == nil {
		env = os.Environ()
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if k == "CREDENTIALS_DIRECTORY" || secretBatonVar(k) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func secretBatonVar(k string) bool {
	if !strings.HasPrefix(k, "BATON_") {
		return false
	}
	for _, w := range []string{"TOKEN", "SECRET", "KEY", "PASSWORD", "PASS", "PEPPER", "TOTP", "CREDENTIAL", "AUTH"} {
		if strings.Contains(k, w) {
			return true
		}
	}
	return false
}

// WithoutEnv returns env without the variables named.
func WithoutEnv(env []string, names ...string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); !slices.Contains(names, k) {
			out = append(out, kv)
		}
	}
	return out
}

// isolate returns env (nil = this process's) for an agent of engine with
// profile: AgentEnv, minus every engine's secret variables except the
// engine's own when it runs on its own login (no profile), plus extra.
func isolate(env []string, engine, profile string, extra []string) []string {
	keep := ownVars[engine]
	if profile != "" {
		keep = nil
	}
	base := AgentEnv(env)
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if SecretVar(k) && !slices.Contains(keep, k) {
			continue
		}
		if profile != "" && strings.HasPrefix(k, "ANTHROPIC_") {
			continue // model overrides of Claude's own setup would misroute a profile
		}
		out = append(out, kv)
	}
	for _, kv := range extra {
		k, _, _ := strings.Cut(kv, "=")
		out = append(WithoutEnv(out, k), kv)
	}
	return out
}

// Need is one variable an engine run needs and the credential it comes
// from ("" = a fixed value).
type Need struct {
	Var        string
	Credential string
	Value      string
}

// ErrNoCredential is returned by EnvFor when a needed credential is not set.
var ErrNoCredential = errors.New("credential not set")

// Needs lists the variables a run of engine with profile and model needs
// beyond its own login: the profile's endpoint and key, the provider key of
// an OpenCode model, Gemini's key. Claude without a profile and Codex need
// none here (the Claude token goes its own way, the Codex login is a file).
// hasCred reports which credentials are set (Gemini without its key falls
// back to a cached Google login). ownLogin is true where an engine may use
// a login of its own (Mac): Antigravity then uses its keyring login, else
// (VM) its Gemini API key mode.
func Needs(engine, profile, model string, hasCred func(string) bool, ownLogin bool) ([]Need, error) {
	if profile != "" {
		p, ok := GetProfile(profile)
		if !ok || p.Engine != engine {
			return nil, fmt.Errorf("profile %q does not run on %s", profile, engine)
		}
		small := p.SmallModel
		if small == "" {
			small = model
		}
		n := []Need{{Var: "ANTHROPIC_BASE_URL", Value: p.BaseURL}, {Var: "ANTHROPIC_AUTH_TOKEN", Credential: CredentialOf(p.Connector)},
			// Claude Code's own traffic (telemetry, updates) must not go to
			// Anthropic with another provider's setup.
			{Var: "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC", Value: "1"}}
		// Every model alias Claude Code resolves stays on the provider
		// (DeepSeek's Claude Code guide sets the same variables).
		if model != "" {
			n = append(n, Need{Var: "ANTHROPIC_DEFAULT_OPUS_MODEL", Value: model}, Need{Var: "ANTHROPIC_DEFAULT_SONNET_MODEL", Value: model})
		}
		if small != "" {
			n = append(n, Need{Var: "ANTHROPIC_SMALL_FAST_MODEL", Value: small}, Need{Var: "ANTHROPIC_DEFAULT_HAIKU_MODEL", Value: small},
				Need{Var: "CLAUDE_CODE_SUBAGENT_MODEL", Value: small})
		}
		if p.EmptyAPIKey {
			n = append(n, Need{Var: "ANTHROPIC_API_KEY", Value: ""})
		}
		return n, nil
	}
	switch engine {
	case Gemini:
		if hasCred != nil && hasCred(CredentialOf("gemini")) {
			return []Need{{Var: "GEMINI_API_KEY", Credential: CredentialOf("gemini")}}, nil
		}
		if !ownLogin {
			return nil, fmt.Errorf("%w: gemini-api-key (on the VM Gemini runs with its API key; baton connector set gemini)", ErrNoCredential)
		}
		// No key: Gemini CLI uses its cached "Login with Google" (Mac).
		return []Need{{Var: "GOOGLE_GENAI_USE_GCA", Value: "true"}}, nil
	case Antigravity:
		if ownLogin {
			return nil, nil // its own keyring login
		}
		// API key mode: the runner also writes modelProvider "gemini" into
		// the run's ~/.gemini/antigravity-cli/settings.json.
		return []Need{{Var: "GEMINI_API_KEY", Credential: CredentialOf("gemini")}}, nil
	case OpenCode:
		n := []Need{{Var: "OPENCODE_DISABLE_AUTOUPDATE", Value: "1"}, {Var: "OPENCODE_DISABLE_LSP_DOWNLOAD", Value: "1"},
			{Var: "OPENCODE_DISABLE_SHARE", Value: "1"}, {Var: "OPENCODE_DISABLE_DEFAULT_PLUGINS", Value: "1"}}
		provider, _, ok := strings.Cut(model, "/")
		if !ok || provider == "" {
			return nil, fmt.Errorf("opencode model %q is not provider/model", model)
		}
		pk, ok := opencodeProviders[provider]
		if !ok {
			return nil, fmt.Errorf("opencode provider %q has no connector in Baton (known: openrouter, deepseek, google)", provider)
		}
		for _, v := range pk.vars {
			n = append(n, Need{Var: v, Credential: CredentialOf(pk.connector)})
		}
		return n, nil
	}
	return nil, nil
}

// opencodeProviders maps an OpenCode provider id to the connector of its
// key and the variables OpenCode reads it from (models.dev provider env).
// Anthropic is deliberately absent: the Claude token is never handed to
// another engine.
// baseURL is the provider's official endpoint (the AI SDK providers'
// defaults), pinned for every run.
var opencodeProviders = map[string]struct {
	connector string
	vars      []string
	baseURL   string
}{
	"openrouter": {"openrouter", []string{"OPENROUTER_API_KEY"}, "https://openrouter.ai/api/v1"},
	"deepseek":   {"deepseek", []string{"DEEPSEEK_API_KEY"}, "https://api.deepseek.com/v1"},
	"google":     {"gemini", []string{"GOOGLE_GENERATIVE_AI_API_KEY", "GEMINI_API_KEY"}, GeminiAPIBase + "/v1beta"},
}

// credentialOf maps a connector to the credential that holds its key.
var credentialOf = map[string]string{
	"gemini": "gemini-api-key", "deepseek": "deepseek-api-key", "openrouter": "openrouter-api-key", "claude": "claude-token",
}

// CredentialOf returns the credential name of a key connector ("" = none).
func CredentialOf(connector string) string { return credentialOf[connector] }

// EnvFor resolves needs into KEY=VALUE pairs with get (the credential
// store). A missing or empty credential is ErrNoCredential naming it.
func EnvFor(needs []Need, get func(string) (string, error)) ([]string, error) {
	out := make([]string, 0, len(needs))
	for _, n := range needs {
		v := n.Value
		if n.Credential != "" {
			var err error
			if get == nil {
				err = ErrNoCredential
			} else {
				v, err = get(n.Credential)
			}
			if err == nil && v == "" {
				err = ErrNoCredential
			}
			if err != nil {
				return nil, fmt.Errorf("%s for %s: %w (set it with `baton connector set %s`)", n.Credential, n.Var, err, connectorOf(n.Credential))
			}
		}
		out = append(out, n.Var+"="+v)
	}
	return out, nil
}

func connectorOf(cred string) string {
	for c, k := range credentialOf {
		if k == cred {
			return c
		}
	}
	return cred
}

// AllowedEnv reports whether a variable may come with a runner request for
// engine and profile: only what Needs can produce, so a request cannot set
// PATH, LD_PRELOAD or another engine's key.
func AllowedEnv(engine, profile, name string) bool {
	if profile != "" {
		return slices.Contains([]string{"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_SMALL_FAST_MODEL",
			"ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL", "CLAUDE_CODE_SUBAGENT_MODEL",
			"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"}, name)
	}
	switch engine {
	case Gemini:
		return name == "GEMINI_API_KEY" || name == "GOOGLE_GENAI_USE_GCA"
	case Antigravity:
		return name == "GEMINI_API_KEY"
	case OpenCode:
		if strings.HasPrefix(name, "OPENCODE_DISABLE_") {
			return true
		}
		for _, p := range opencodeProviders {
			if slices.Contains(p.vars, name) {
				return true
			}
		}
	}
	return false
}

// ProfileSecrets lists the values in env that are secrets (for scrubbing
// logs and errors): the credentials and the run's agent-tools token.
func ProfileSecrets(env []string) []string {
	var out []string
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if v != "" && (k == AgentToolsTokenEnv || slices.Contains(credVars, k)) {
			out = append(out, v)
		}
	}
	return out
}
