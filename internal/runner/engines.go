package runner

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"baton/internal/dispatch"
	"baton/internal/engines"
)

// opAgy writes Antigravity's settings for its Gemini API key mode into the
// fresh run HOME (fixed content, nothing from the request).
const opAgy = "agy"

// agySettings selects Antigravity's Gemini API key mode (GEMINI_API_KEY);
// its own login lives in the OS keyring, which a run cannot use.
const agySettings = `{"modelProvider":"gemini"}` + "\n"

// opClaude writes the user settings of a Claude run into the fresh run
// HOME: fixed content, nothing from the request or the repository (a
// Claude run on the VM loads only these, --setting-sources user).
const opClaude = "claude"

// claudeSettings are a VM Claude run's user settings.
const claudeSettings = `{"env":{"DISABLE_AUTOUPDATER":"1"}}` + "\n"

// maxEngineEnv bounds the variables a request may carry.
const maxEngineEnv = 16

// validateEngine checks the engine part of a request: a known engine, a
// profile that runs on it, the Claude token only for Claude without a
// profile, and only variables the engine and profile may get (one line
// each). A Gemini run uses its API key: the runner hands no Google login
// to a run (see engines.LoginFile).
func validateEngine(r dispatch.RemoteRequest) error {
	if !engines.Known(r.Tool) {
		return fmt.Errorf("unknown tool %q", r.Tool)
	}
	if !engines.ValidModel(r.Model) {
		return fmt.Errorf("model %q is not a model id", r.Model)
	}
	if p := r.Price; p != nil {
		for _, v := range []float64{p.In, p.Out, p.CacheRead, p.CacheWrite} {
			if v < 0 || v > 1e4 || v != v {
				return errors.New("bad price")
			}
		}
	}
	if r.Profile != "" {
		if p, ok := engines.GetProfile(r.Profile); !ok || p.Engine != r.Tool {
			return fmt.Errorf("profile %q does not run on %s", r.Profile, r.Tool)
		}
	}
	if r.NoTools && (r.Tool != engines.Claude || !r.ReportOnly) {
		return errors.New("a run without tools is a Claude report run")
	}
	if r.ClaudeToken != "" && (r.Tool != engines.Claude || r.Profile != "") {
		return errors.New("the claude token goes only with a claude run without a profile")
	}
	if len(r.EngineEnv) > maxEngineEnv {
		return errors.New("too many engine variables")
	}
	for _, kv := range r.EngineEnv {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "GOOGLE_GENAI_USE_GCA" || !engines.AllowedEnv(r.Tool, r.Profile, k) {
			return fmt.Errorf("engine variable %q not allowed for %s", k, r.Tool)
		}
		if strings.ContainsAny(v, "\x00\n\r") || len(v) > 4096 {
			return fmt.Errorf("engine variable %s: bad value", k)
		}
		if k == "ANTHROPIC_BASE_URL" {
			if p, _ := engines.GetProfile(r.Profile); v != p.BaseURL {
				return fmt.Errorf("ANTHROPIC_BASE_URL must be the %s endpoint", r.Profile)
			}
		}
	}
	if r.Tool == engines.Gemini && !envHas(r.EngineEnv, "GEMINI_API_KEY") {
		return errors.New("a gemini run needs GEMINI_API_KEY (baton connector set gemini)")
	}
	if r.Tool == engines.Antigravity && !envHas(r.EngineEnv, "GEMINI_API_KEY") {
		return errors.New("an antigravity run needs GEMINI_API_KEY (its API key mode; baton connector set gemini)")
	}
	return nil
}

// agentFor returns the runner of the request's engine with the runner's
// binaries. Claude with a profile gets no Claude token.
func (s *Server) agentFor(req dispatch.RemoteRequest) dispatch.Runner {
	switch req.Tool {
	case engines.Claude:
		r := dispatch.ClaudeRunner{Bin: binOr(s.ClaudeBin, "claude")}
		// Every Claude run here loads only the user settings the runner
		// wrote (claudeHome), never the repository's.
		if req.Profile == "" {
			tok := req.ClaudeToken
			r.Token = func() (string, error) { return tok, nil }
		}
		return r
	case engines.Codex:
		return dispatch.CodexRunner{Bin: binOr(s.CodexBin, "codex")}
	case engines.Antigravity:
		a := s.Agy
		a.Bin = engines.BinFor(engines.Antigravity, s.EngineBins)
		return a
	}
	return engines.For(req.Tool, map[string]string{req.Tool: engines.BinFor(req.Tool, s.EngineBins)})
}

// envHas reports a variable with a value in env.
func envHas(env []string, name string) bool {
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); k == name && v != "" {
			return true
		}
	}
	return false
}

// agyRun is the helper's agy op: HOME/.gemini/antigravity-cli/settings.json
// in the fresh HOME setup made; every directory is new (Mkdir does not
// follow a link) and the file is created, never overwritten.
func agyRun(dir string) error {
	p := filepath.Join(dir, "home")
	for _, part := range []string{".gemini", "antigravity-cli"} {
		p = filepath.Join(p, part)
		if err := os.Mkdir(p, 0o700); err != nil {
			return err
		}
	}
	return writeNew(filepath.Join(p, "settings.json"), []byte(agySettings), 0o600)
}

// claudeHome is the helper's claude op: HOME/.claude/settings.json in the
// fresh HOME setup made (a new directory, a new file).
func claudeHome(dir string) error {
	p := filepath.Join(dir, "home", ".claude")
	if err := os.Mkdir(p, 0o700); err != nil {
		return err
	}
	return writeNew(filepath.Join(p, "settings.json"), []byte(claudeSettings), 0o600)
}

// scrubSecrets replaces the request's secret values in s.
func scrubSecrets(s string, req dispatch.RemoteRequest) string {
	secrets := engines.ProfileSecrets(req.EngineEnv)
	if req.ClaudeToken != "" {
		secrets = append(secrets, req.ClaudeToken)
	}
	if req.AgentToolsToken != "" {
		secrets = append(secrets, req.AgentToolsToken)
	}
	if u, err := url.Parse(req.EgressProxy); err == nil && u.User != nil {
		if pw, ok := u.User.Password(); ok {
			secrets = append(secrets, pw)
		}
	}
	for _, v := range secrets {
		if len(v) >= 6 {
			s = strings.ReplaceAll(s, v, "***")
		}
	}
	return s
}
