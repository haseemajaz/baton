// Package engines holds the agent CLIs Baton can dispatch work to: how each
// starts headless with auto-approval, which environment it needs (and only
// from its own connector), how its output is parsed into a summary, usage,
// cost and plan-limit readings, and what its exit codes mean.
//
// The dispatcher calls an engine through Runner; the server role's runner
// calls the same adapters as the agent user. Claude Code and Codex are the
// adapters Baton always had (moved here unchanged); Gemini CLI, Antigravity
// CLI and OpenCode are new, as are the provider profiles (DeepSeek,
// OpenRouter) that run through Claude Code against another endpoint.
package engines

import (
	"context"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Engine ids (the runs.tool column and the runner request's tool).
const (
	Claude      = "claude"
	Codex       = "codex"
	Gemini      = "gemini"
	Antigravity = "antigravity"
	OpenCode    = "opencode"
)

// Provider profiles that run through Claude Code ("" = Claude's own login).
const (
	ProfileDeepSeek   = "deepseek"
	ProfileOpenRouter = "openrouter"
)

// RunSpec is one agent run.
type RunSpec struct {
	RunID, Tool, Model, Worktree, Prompt, SessionID, LogDir string
	CapUSD                                                  float64
	Timeout                                                 time.Duration
	// Env is the complete child environment (nil = inherit), including the
	// push guard from PushGuardEnv.
	Env []string
	// OnStart receives the agent's pid once the process runs.
	OnStart func(pid int)
	// Prepare, when set, adjusts the agent's command before it starts
	// (the runner places it into the run's cgroup).
	Prepare func(cmd *exec.Cmd)
	// SummaryFile is where Codex writes its last message ("" = LogDir/
	// summary.md). The server role's runner points it into the run dir: its
	// log dir is not writable for the agent user.
	SummaryFile string
	// Profile is the provider profile of a Claude run ("" = Claude's own
	// login or token).
	Profile string
	// EngineEnv are the KEY=VALUE pairs of the run's engine or profile, read
	// from its own connector (the secret included). Every engine's secret
	// variables are removed from Env first; only these are added back.
	EngineEnv []string
	// Price is the model's price from Baton's table for the cost watchdog
	// (nil = none known: the engine's reported cost alone counts).
	Price *Price
	// UserSettingsOnly makes Claude load only user settings (the run's own
	// HOME), never the repository's .claude settings (server role).
	UserSettingsOnly bool
	// NoTools starts Claude with no tools at all (--tools ""): no Bash, no file writes, no web, no
	// MCP. It is the autopilot's review agent, which only reads the text it is given.
	NoTools bool
	// DenyWeb removes WebFetch and WebSearch from a Claude run (they are allowed unless set). The
	// server role sets it for every unattended run of a project that has not opted in (T-56): a
	// fetched page is the easiest way to steer an agent that holds a token.
	DenyWeb bool
	// AgentTools is the run's grant of Baton's agent tools (server role, T-74; nil = none): the run
	// starts with Baton's per-run MCP server and may call exactly those tools.
	AgentTools *AgentTools
}

// summaryFile is where Codex writes its last message.
func (s RunSpec) summaryFile() string {
	if s.SummaryFile != "" {
		return s.SummaryFile
	}
	return filepath.Join(s.LogDir, "summary.md")
}

// Result is what an agent run produced. Err is non-nil when the agent did
// not finish normally; a timeout wraps context.DeadlineExceeded.
type Result struct {
	USD     float64
	Summary string
	Err     error
	// Usage is what the engine reported about the run (nil = nothing; Claude
	// and Codex usage comes from their session logs instead).
	Usage *Usage
	// Limits are plan-limit readings the engine reported (none so far).
	Limits []Limit
	// Denials are the tool calls the engine refused for lack of permission
	// (Claude's permission_denials), at most MaxDenials, one line each.
	Denials []string
}

// MaxDenials bounds Result.Denials; DenialWidth bounds one entry.
const (
	MaxDenials  = 3
	DenialWidth = 100
)

// Usage is one run's token usage as an engine reported it.
type Usage struct {
	Model      string `json:"model"`
	Input      int64  `json:"input"`
	Output     int64  `json:"output"`
	CacheRead  int64  `json:"cache_read"`
	CacheWrite int64  `json:"cache_write"`
	// CostUSD is the cost the engine reported (OpenCode, OpenRouter); 0 =
	// none reported, the price table applies.
	CostUSD float64 `json:"cost_usd"`
}

// Empty reports whether u holds no tokens and no cost.
func (u *Usage) Empty() bool {
	return u == nil || (u.Input == 0 && u.Output == 0 && u.CacheRead == 0 && u.CacheWrite == 0 && u.CostUSD == 0)
}

// Limit is one plan-limit window an engine reported.
type Limit struct {
	Name     string  `json:"name"`
	UsedPct  float64 `json:"used_pct"`
	ResetsAt int64   `json:"resets_at"`
}

// Runner runs one agent.
type Runner interface {
	Run(ctx context.Context, s RunSpec) Result
}

// Info describes an engine for routing, the UI and the probes.
type Info struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Bin is the default binary name (found on PATH).
	Bin string `json:"bin"`
	// VersionArgs print the version.
	VersionArgs []string `json:"-"`
	// Experimental engines are off until enabled and say so in the UI.
	Experimental bool `json:"experimental"`
	// Connectors hold its credentials: an API key connector, an interactive
	// login, or both (any one configured is enough).
	Connectors []string `json:"connectors"`
	// OwnLogin is true when the engine can use a login of its own that Baton
	// does not manage (Claude Code and Codex on the Mac).
	OwnLogin bool `json:"own_login"`
	// Profiles are the provider profiles it runs.
	Profiles []string `json:"profiles"`
	// Models are suggestions for the routing table (the field is free text).
	Models []string `json:"models"`
	// ModelFormat explains the model field.
	ModelFormat string `json:"model_format"`
	Note        string `json:"note"`
	// Exits maps exit codes to their meaning.
	Exits map[int]string `json:"exits"`
	// StreamsUsage: the engine reports usage while it runs, so Baton's cost
	// watchdog can stop it at the run's cap. Without it a run's spend is
	// bounded only by a limit set on the key at the provider.
	StreamsUsage bool `json:"streams_usage"`
}

// Profile is a provider profile: Claude Code against another endpoint.
type Profile struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Engine    string   `json:"engine"`
	Connector string   `json:"connector"`
	BaseURL   string   `json:"base_url"`
	Models    []string `json:"models"`
	// SmallModel is set as Claude Code's small/fast model so its background
	// calls stay on this provider ("" = the run's model).
	SmallModel string `json:"small_model"`
	// EmptyAPIKey sets ANTHROPIC_API_KEY to "" (OpenRouter's instructions).
	EmptyAPIKey bool `json:"empty_api_key"`
}

var infos = []Info{
	{ID: Claude, Name: "Claude Code", Bin: "claude", VersionArgs: []string{"--version"}, Connectors: []string{"claude"}, OwnLogin: true,
		Profiles: []string{ProfileDeepSeek, ProfileOpenRouter}, Models: []string{"claude-sonnet-5-5", "claude-opus-5-5", "claude-haiku-5-5"},
		ModelFormat: "Claude model id; with a profile, the provider's model id",
		Exits:       map[int]string{0: "finished (is_error in the result says how)", 1: "error (see the result subtype)"}},
	{ID: Codex, Name: "Codex", Bin: "codex", VersionArgs: []string{"--version"}, Connectors: []string{"codex"}, OwnLogin: true,
		ModelFormat: "OpenAI model id; empty = Codex's configured default",
		Exits:       map[int]string{0: "finished", 1: "error"}},
	{ID: Gemini, Name: "Gemini CLI", Bin: "gemini", VersionArgs: []string{"--version"}, Connectors: []string{"gemini", "google-login"},
		Models: []string{"gemini-3.1-pro-preview", "gemini-3.8-flash", "gemini-3-flash-preview"}, ModelFormat: "Gemini model id (or alias pro, flash)",
		Note:  "API key (gemini) or the cached Login with Google (google-login). Google moved unpaid and Google One users to Antigravity CLI on 2026-06-18.",
		Exits: geminiExits},
	{ID: Antigravity, Name: "Antigravity CLI", Bin: "agy", VersionArgs: []string{"--version"}, Experimental: true, Connectors: []string{"antigravity", "gemini"},
		ModelFormat: "agy model id (agy models); empty = its default",
		Note: "Experimental: runs under a pseudo-terminal with --print-timeout, a hard timeout and an idle watchdog (agy -p is reported to hang without a TTY). " +
			"On the Mac it uses its own login (OS keyring); on the VM only the Gemini API key mode works (the keyring login cannot be copied into a run).",
		Exits: map[int]string{0: "finished (permission denials are soft and also exit 0)", 1: "run failed", 2: "control event or slash command"}},
	{ID: OpenCode, Name: "OpenCode", Bin: "opencode", VersionArgs: []string{"--version"}, Connectors: []string{"openrouter", "deepseek", "gemini"}, StreamsUsage: true,
		Models:      []string{"openrouter/anthropic/claude-sonnet-5", "deepseek/deepseek-v4-pro", "google/gemini-3.1-pro-preview"},
		ModelFormat: "provider/model; the provider picks the key (openrouter, deepseek, google)",
		Note:        "Keys come from the provider's connector; OpenCode needs none of its own.",
		Exits:       map[int]string{0: "finished", 1: "error (an error event says why)"}},
}

var profiles = []Profile{
	{ID: ProfileDeepSeek, Name: "DeepSeek", Engine: Claude, Connector: "deepseek", BaseURL: "https://api.deepseek.com/anthropic",
		Models: []string{"deepseek-v4-pro", "deepseek-flash"}, SmallModel: "deepseek-flash"},
	{ID: ProfileOpenRouter, Name: "OpenRouter", Engine: Claude, Connector: "openrouter", BaseURL: "https://openrouter.ai/api",
		Models: []string{"anthropic/claude-sonnet-5", "anthropic/claude-opus-5"}, EmptyAPIKey: true},
}

// geminiExits are Gemini CLI's exit codes (packages/core/src/utils/errors.ts,
// the FatalError classes).
var geminiExits = map[int]string{0: "finished", 1: "error", 41: "authentication failed or required", 42: "bad input",
	44: "sandbox error", 52: "bad configuration", 53: "turn limit reached", 54: "tool execution failed",
	55: "untrusted workspace", 130: "cancelled"}

// All returns every engine in display order.
func All() []Info {
	out := make([]Info, len(infos))
	copy(out, infos)
	return out
}

// Get returns one engine.
func Get(id string) (Info, bool) {
	i := slices.IndexFunc(infos, func(x Info) bool { return x.ID == id })
	if i < 0 {
		return Info{}, false
	}
	return infos[i], true
}

// Known reports whether id is an engine.
func Known(id string) bool { _, ok := Get(id); return ok }

// Profiles returns every provider profile.
func Profiles() []Profile {
	out := make([]Profile, len(profiles))
	copy(out, profiles)
	return out
}

// GetProfile returns one profile.
func GetProfile(id string) (Profile, bool) {
	i := slices.IndexFunc(profiles, func(x Profile) bool { return x.ID == id })
	if i < 0 {
		return Profile{}, false
	}
	return profiles[i], true
}

// ExitMeaning says what an engine's exit code means ("" = unknown).
func ExitMeaning(engine string, code int) string {
	if in, ok := Get(engine); ok {
		return in.Exits[code]
	}
	return ""
}

// For returns the runner of an engine with its default binary (bins
// overrides it per engine id). Unknown ids get Claude, as before engines.
func For(engine string, bins map[string]string) Runner {
	bin := bins[engine]
	switch engine {
	case Codex:
		return CodexRunner{Bin: bin}
	case Gemini:
		return GeminiRunner{Bin: bin}
	case Antigravity:
		return AntigravityRunner{Bin: bin}
	case OpenCode:
		return OpenCodeRunner{Bin: bin}
	}
	return ClaudeRunner{Bin: bin}
}

// BinFor is the binary an engine runs ("" in bins = its default name).
func BinFor(engine string, bins map[string]string) string {
	if b := bins[engine]; b != "" {
		return b
	}
	in, _ := Get(engine)
	return binOr(in.Bin, engine)
}

func binOr(bin, def string) string {
	if bin == "" {
		return def
	}
	return bin
}

// modelPattern is what a model id may look like: no leading "-" (it would
// be read as a flag), no spaces or control characters, at most 120 bytes.
var modelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,119}$`)

// ValidModel reports a model id Baton passes to an engine ("" = the
// engine's default).
func ValidModel(m string) bool { return m == "" || modelPattern.MatchString(m) }

// Metered reports whether a run of engine/profile is under Baton's cost
// watchdog (it streams usage); Claude and Codex on their own logins are
// bounded as before (Claude's --max-budget-usd, Codex's plan).
func Metered(engine, profile string) bool {
	if profile != "" {
		return true // Claude Code with stream-json
	}
	in, ok := Get(engine)
	return ok && in.StreamsUsage
}

// Legacy reports Claude or Codex on their own login: checked and bounded
// as before engines.
func Legacy(engine, profile string) bool {
	return profile == "" && (engine == Claude || engine == Codex)
}

// PriceModel is the id a run's model has in the price table: a profile
// without a model runs its first one; OpenCode's provider prefix goes
// ("openrouter/anthropic/x" -> "anthropic/x", "deepseek/deepseek-v4-pro"
// -> "deepseek-v4-pro").
func PriceModel(engine, profile, model string) string {
	if model == "" && profile != "" {
		if p, ok := GetProfile(profile); ok && len(p.Models) > 0 {
			model = p.Models[0]
		}
	}
	if engine == OpenCode {
		if _, rest, ok := strings.Cut(model, "/"); ok {
			return rest
		}
	}
	return model
}
