package connectors

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"baton/internal/engines"
)

// The connectors of the engines besides Claude and Codex: API keys for
// Gemini, DeepSeek and OpenRouter (their Test asks a free endpoint that
// lists models or describes the key; nothing is generated, nothing billed),
// and the interactive logins of Gemini CLI (Google) and Antigravity CLI.
// OpenCode needs no connector of its own: it uses the provider's key.
func init() {
	Kinds = append(Kinds, "gemini", "google-login", "antigravity", "deepseek", "openrouter")
	kinds["gemini"] = &kind{name: "gemini", secret: engines.CredentialOf("gemini"), needSecret: true, timeout: 30 * time.Second, test: testGeminiKey}
	kinds["deepseek"] = &kind{name: "deepseek", secret: engines.CredentialOf("deepseek"), needSecret: true, timeout: 30 * time.Second, test: testDeepSeekKey}
	kinds["openrouter"] = &kind{name: "openrouter", secret: engines.CredentialOf("openrouter"), needSecret: true, timeout: 30 * time.Second, test: testOpenRouterKey}
	kinds["google-login"] = &kind{name: "google-login", login: true, present: googleLoginPresent,
		setCmd: "gemini (choose Login with Google; Mac only: the VM uses the gemini key)", timeout: 30 * time.Second, test: testGoogleLogin}
	kinds["antigravity"] = &kind{name: "antigravity", login: true, present: agyLoginPresent,
		setCmd: "agy login (on the Mac; the VM uses the gemini key)", timeout: 30 * time.Second, test: testAgyLogin}
}

// Key-check endpoints (documented, free; checked 2026-12-19).
var (
	// ai.google.dev/api/models#method:-models.list
	geminiModelsURL = "https://generativelanguage.googleapis.com/v1beta/models?pageSize=1"
	// api-docs.deepseek.com/api/list-models
	deepseekModelsURL = "https://api.deepseek.com/models"
	// openrouter.ai/docs/api-reference/api-keys/get-current-key
	openrouterKeyURL = "https://openrouter.ai/api/v1/key"
)

func testGeminiKey(r *Registry, ctx context.Context, in *testInput) (bool, string) {
	var v struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if _, err := r.getJSON(ctx, geminiModelsURL, map[string]string{"x-goog-api-key": in.secret}, &v); err != nil {
		return false, "Gemini API GET /v1beta/models failed: " + err.Error()
	}
	return true, "key valid (model list readable; free call, nothing generated)"
}

func testDeepSeekKey(r *Registry, ctx context.Context, in *testInput) (bool, string) {
	var v struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if _, err := r.getJSON(ctx, deepseekModelsURL, map[string]string{"Authorization": "Bearer " + in.secret}, &v); err != nil {
		return false, "DeepSeek GET /models failed: " + err.Error()
	}
	ids := make([]string, 0, len(v.Data))
	for _, m := range v.Data {
		ids = append(ids, m.ID)
	}
	return true, fmt.Sprintf("key valid; models: %s (free call, nothing generated)", clip(fmt.Sprint(ids), 120))
}

func testOpenRouterKey(r *Registry, ctx context.Context, in *testInput) (bool, string) {
	var v struct {
		Data struct {
			Label          string   `json:"label"`
			Usage          float64  `json:"usage"`
			Limit          *float64 `json:"limit"`
			LimitRemaining *float64 `json:"limit_remaining"`
			IsFreeTier     bool     `json:"is_free_tier"`
		} `json:"data"`
	}
	if _, err := r.getJSON(ctx, openrouterKeyURL, map[string]string{"Authorization": "Bearer " + in.secret}, &v); err != nil {
		return false, "OpenRouter GET /api/v1/key failed: " + err.Error()
	}
	d := fmt.Sprintf("key valid; used $%.2f", v.Data.Usage)
	if v.Data.LimitRemaining != nil {
		d += fmt.Sprintf(", $%.2f of its limit left", *v.Data.LimitRemaining)
	}
	if v.Data.IsFreeTier {
		d += " (free tier)"
	}
	return true, d
}

// googleLoginPresent: Gemini CLI's own ~/.gemini/oauth_creds.json; never
// on the VM, where a run could keep or replace a refresh token handed to
// it (Gemini runs there with its key).
func googleLoginPresent(r *Registry) bool {
	if r.NoOwnLogins {
		return false
	}
	l, _ := engines.LoginOf("google-login")
	fi, err := os.Stat(filepath.Join(r.home(), filepath.FromSlash(l.HomePath)))
	return err == nil && fi.Mode().IsRegular()
}

func testGoogleLogin(_ *Registry, _ context.Context, _ *testInput) (bool, string) {
	return true, "Gemini CLI's cached Google login is present (~/.gemini/oauth_creds.json)"
}

// agyLoginPresent: `agy login --status` on this machine; never on the VM
// (Antigravity keeps its login in the OS keyring, which a run cannot use).
// The answer is cached for a minute: the connector list asks it.
func agyLoginPresent(r *Registry) bool {
	if r.NoOwnLogins {
		return false
	}
	bin := r.AgyBin
	if bin == "" {
		bin = "agy"
	}
	if _, err := exec.LookPath(bin); err != nil {
		return false
	}
	agyMu.Lock()
	defer agyMu.Unlock()
	if time.Since(agyAt) < time.Minute {
		return agyOK
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	agyOK, agyAt = engines.AgyLoggedIn(ctx, bin, engines.Exec(r.exec())), time.Now()
	return agyOK
}

var (
	agyMu sync.Mutex
	agyAt time.Time
	agyOK bool
)

func testAgyLogin(_ *Registry, _ context.Context, _ *testInput) (bool, string) {
	return true, "agy login --status: signed in"
}
