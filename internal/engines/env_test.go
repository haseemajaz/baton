package engines

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// The values below are fake placeholders, never real keys.
var inherited = []string{"PATH=/bin", "HOME=/h", "CLAUDE_CODE_OAUTH_TOKEN=tok-claude", "ANTHROPIC_API_KEY=ak", "ANTHROPIC_MODEL=claude-x",
	"OPENAI_API_KEY=oa", "GEMINI_API_KEY=gk-inherited", "OPENROUTER_API_KEY=or-inherited", "BATON_SECRET_PEPPER=p", "CREDENTIALS_DIRECTORY=/c"}

func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func TestIsolate(t *testing.T) {
	tests := []struct {
		name, engine, profile string
		extra                 []string
		want, absent          []string
	}{
		{name: "claude own login keeps its own vars only", engine: Claude,
			want:   []string{"CLAUDE_CODE_OAUTH_TOKEN=tok-claude", "ANTHROPIC_API_KEY=ak", "ANTHROPIC_MODEL=claude-x", "PATH=/bin"},
			absent: []string{"OPENAI_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY", "BATON_SECRET_PEPPER", "CREDENTIALS_DIRECTORY"}},
		{name: "codex keeps OPENAI_API_KEY", engine: Codex, want: []string{"OPENAI_API_KEY=oa"},
			absent: []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "GEMINI_API_KEY"}},
		{name: "profile never sees the Claude token", engine: Claude, profile: ProfileDeepSeek,
			extra:  []string{"ANTHROPIC_AUTH_TOKEN=ds-key", "ANTHROPIC_BASE_URL=https://api.deepseek.com/anthropic"},
			want:   []string{"ANTHROPIC_AUTH_TOKEN=ds-key", "ANTHROPIC_BASE_URL=https://api.deepseek.com/anthropic"},
			absent: []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_MODEL", "OPENROUTER_API_KEY", "GEMINI_API_KEY"}},
		{name: "gemini gets only its connector's key", engine: Gemini, extra: []string{"GEMINI_API_KEY=gk-connector"},
			want: []string{"GEMINI_API_KEY=gk-connector"}, absent: []string{"CLAUDE_CODE_OAUTH_TOKEN", "OPENROUTER_API_KEY", "OPENAI_API_KEY"}},
		{name: "opencode without key keeps none", engine: OpenCode,
			absent: []string{"GEMINI_API_KEY", "OPENROUTER_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isolate(inherited, tt.engine, tt.profile, tt.extra)
			m := envMap(got)
			for _, kv := range tt.want {
				if !slices.Contains(got, kv) {
					t.Errorf("missing %s in %v", kv, got)
				}
			}
			for _, k := range tt.absent {
				if _, ok := m[k]; ok {
					t.Errorf("%s leaked: %v", k, got)
				}
			}
		})
	}
}

func TestNeedsAndEnvFor(t *testing.T) {
	store := map[string]string{"deepseek-api-key": "ds-key", "openrouter-api-key": "or-key", "gemini-api-key": "gm-key"}
	has := func(c string) bool { return store[c] != "" }
	get := func(c string) (string, error) {
		if v := store[c]; v != "" {
			return v, nil
		}
		return "", errors.New("not found")
	}
	tests := []struct {
		name, engine, profile, model string
		own                          bool
		want                         []string
		absent                       []string
		err                          string
	}{
		{name: "deepseek", engine: Claude, profile: ProfileDeepSeek, model: "deepseek-v4-pro",
			want: []string{"ANTHROPIC_BASE_URL=https://api.deepseek.com/anthropic", "ANTHROPIC_AUTH_TOKEN=ds-key",
				"ANTHROPIC_DEFAULT_OPUS_MODEL=deepseek-v4-pro", "ANTHROPIC_DEFAULT_HAIKU_MODEL=deepseek-flash", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1"},
			absent: []string{"ANTHROPIC_API_KEY"}},
		{name: "openrouter empties the API key", engine: Claude, profile: ProfileOpenRouter, model: "anthropic/claude-sonnet-5",
			want: []string{"ANTHROPIC_BASE_URL=https://openrouter.ai/api", "ANTHROPIC_AUTH_TOKEN=or-key", "ANTHROPIC_API_KEY=",
				"ANTHROPIC_SMALL_FAST_MODEL=anthropic/claude-sonnet-5"}},
		{name: "profile on the wrong engine", engine: Gemini, profile: ProfileDeepSeek, err: "does not run on"},
		{name: "gemini key", engine: Gemini, want: []string{"GEMINI_API_KEY=gm-key"}},
		{name: "opencode openrouter", engine: OpenCode, model: "openrouter/anthropic/claude-sonnet-5",
			want: []string{"OPENROUTER_API_KEY=or-key", "OPENCODE_DISABLE_AUTOUPDATE=1"}, absent: []string{"DEEPSEEK_API_KEY", "GEMINI_API_KEY"}},
		{name: "opencode google", engine: OpenCode, model: "google/gemini-3.1-pro-preview",
			want: []string{"GOOGLE_GENERATIVE_AI_API_KEY=gm-key", "GEMINI_API_KEY=gm-key"}},
		{name: "opencode anthropic refused", engine: OpenCode, model: "anthropic/claude-sonnet-5", err: "no connector"},
		{name: "opencode bad model", engine: OpenCode, model: "gpt-x", err: "provider/model"},
		{name: "antigravity own login", engine: Antigravity, own: true},
		{name: "antigravity on the VM", engine: Antigravity, want: []string{"GEMINI_API_KEY=gm-key"}},
		{name: "claude own login", engine: Claude, own: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			needs, err := Needs(tt.engine, tt.profile, tt.model, has, tt.own)
			var env []string
			if err == nil {
				env, err = EnvFor(needs, get)
			}
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("err %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, kv := range tt.want {
				if !slices.Contains(env, kv) {
					t.Errorf("missing %s in %v", kv, env)
				}
			}
			m := envMap(env)
			for _, k := range tt.absent {
				if _, ok := m[k]; ok {
					t.Errorf("%s set: %v", k, env)
				}
			}
			for _, kv := range env {
				k, _, _ := strings.Cut(kv, "=")
				if !AllowedEnv(tt.engine, tt.profile, k) {
					t.Errorf("Needs produced %s, which AllowedEnv refuses", k)
				}
			}
		})
	}
}

func TestEnvForMissingCredentialNamesIt(t *testing.T) {
	needs, err := Needs(Claude, ProfileOpenRouter, "m", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = EnvFor(needs, func(string) (string, error) { return "", nil })
	if !errors.Is(err, ErrNoCredential) || !strings.Contains(err.Error(), "openrouter-api-key") || !strings.Contains(err.Error(), "baton connector set openrouter") {
		t.Fatalf("%v", err)
	}
}

func TestAllowedEnvRefusesOthers(t *testing.T) {
	for _, c := range []struct{ engine, profile, name string }{
		{Gemini, "", "PATH"}, {Gemini, "", "LD_PRELOAD"}, {Gemini, "", "OPENROUTER_API_KEY"}, {OpenCode, "", "CLAUDE_CODE_OAUTH_TOKEN"},
		{Claude, ProfileDeepSeek, "CLAUDE_CODE_OAUTH_TOKEN"}, {Claude, "", "ANTHROPIC_AUTH_TOKEN"}, {Codex, "", "OPENAI_API_KEY"},
		{Antigravity, "", "GOOGLE_GENAI_USE_GCA"},
		{Gemini, "", "HTTPS_PROXY"}, {Gemini, "", "https_proxy"}, {Antigravity, "", "ALL_PROXY"}, {OpenCode, "", "HTTP_PROXY"},
		{Gemini, "", "NODE_TLS_REJECT_UNAUTHORIZED"}, {OpenCode, "", "NODE_TLS_REJECT_UNAUTHORIZED"}, {Claude, ProfileDeepSeek, "HTTPS_PROXY"},
	} {
		if AllowedEnv(c.engine, c.profile, c.name) {
			t.Errorf("%s/%s may set %s", c.engine, c.profile, c.name)
		}
	}
}

type fakeCreds struct {
	has    map[string]bool
	logins map[string]bool
}

func (f fakeCreds) Has(c string) bool   { return f.has[c] }
func (f fakeCreds) Login(n string) bool { return f.logins[n] }
func creds(has ...string) fakeCreds {
	f := fakeCreds{has: map[string]bool{}, logins: map[string]bool{}}
	for _, h := range has {
		if l, ok := strings.CutPrefix(h, "login:"); ok {
			f.logins[l] = true
		} else {
			f.has[h] = true
		}
	}
	return f
}

func TestReady(t *testing.T) {
	tests := []struct {
		engine, profile, model string
		c                      fakeCreds
		own                    bool
		ok                     bool
	}{
		{Claude, "", "", creds(), true, true},
		{Claude, "", "", creds(), false, false},
		{Claude, "", "", creds("claude-token"), false, true},
		{Claude, ProfileDeepSeek, "deepseek-flash", creds("claude-token"), true, false},
		{Claude, ProfileDeepSeek, "deepseek-flash", creds("deepseek-api-key"), false, true},
		{Codex, "", "", creds(), false, false},
		{Codex, "", "", creds("login:codex"), false, true},
		{Gemini, "", "", creds("login:google-login"), true, true},
		{Gemini, "", "", creds("login:google-login"), false, false}, // the VM never uses a Google login
		{Gemini, "", "", creds(), true, false},
		{Antigravity, "", "", creds("login:antigravity"), true, true},
		{Antigravity, "", "", creds("login:antigravity"), false, false},
		{Antigravity, "", "", creds("gemini-api-key"), false, true},
		{OpenCode, "", "deepseek/deepseek-flash", creds("openrouter-api-key"), true, false},
		{OpenCode, "", "deepseek/deepseek-flash", creds("deepseek-api-key"), true, true},
		{"nope", "", "", creds(), true, false},
	}
	for _, tt := range tests {
		why := Ready(tt.engine, tt.profile, tt.model, tt.c, tt.own)
		if (why == "") != tt.ok {
			t.Errorf("Ready(%s, %s, %s, own=%v) = %q, want ok=%v", tt.engine, tt.profile, tt.model, tt.own, why, tt.ok)
		}
	}
}

// TestGeminiWithoutKey: the cached Google login only where engines use
// their own logins (Mac); the VM needs the key.
func TestGeminiWithoutKey(t *testing.T) {
	none := func(string) bool { return false }
	needs, err := Needs(Gemini, "", "", none, true)
	if err != nil || len(needs) != 1 || needs[0].Var != "GOOGLE_GENAI_USE_GCA" || needs[0].Credential != "" {
		t.Fatalf("Mac: %v %v", needs, err)
	}
	if _, err := Needs(Gemini, "", "", none, false); !errors.Is(err, ErrNoCredential) || !strings.Contains(err.Error(), "baton connector set gemini") {
		t.Fatalf("VM: %v", err)
	}
}
