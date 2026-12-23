package connectors

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/state"
)

const secretVal = "SUPER-SECRET-VALUE-9f3a"

var epoch = time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

func newDB(t *testing.T) *state.DB {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// fakeHTTP routes "host/path" to canned responses and records requests.
type fakeHTTP struct {
	mu     sync.Mutex
	routes map[string]fakeResp
	reqs   []*http.Request
	bodies []string
}

type fakeResp struct {
	code int
	body string
	err  error
}

func (f *fakeHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, r)
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		f.bodies = append(f.bodies, string(b))
	}
	resp, ok := f.routes[r.URL.Host+r.URL.Path]
	if !ok {
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("{}")), Request: r}, nil
	}
	if resp.err != nil {
		return nil, resp.err
	}
	return &http.Response{StatusCode: resp.code, Body: io.NopCloser(strings.NewReader(resp.body)), Request: r, Header: http.Header{}}, nil
}

func (f *fakeHTTP) client() *http.Client { return &http.Client{Transport: f} }

// fakeExec records calls (argv and env) and answers by command name.
type fakeExec struct {
	mu    sync.Mutex
	calls []execCall
	out   map[string]string
	err   map[string]error
}

type execCall struct {
	name string
	args []string
	env  []string
}

func (f *fakeExec) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, execCall{name, args, EnvFrom(ctx)})
	return []byte(f.out[name]), f.err[name]
}

func newReg(t *testing.T) (*Registry, *fakeHTTP, *fakeExec, *credentials.Memory) {
	t.Helper()
	h := &fakeHTTP{routes: map[string]fakeResp{}}
	e := &fakeExec{out: map[string]string{}, err: map[string]error{}}
	creds := credentials.NewMemory()
	r := &Registry{DB: newDB(t), Creds: creds, Exec: e.run, HTTP: h.client(), Now: func() time.Time { return epoch }, Home: t.TempDir(),
		Identity: func(*http.Request) (string, bool) { return "owner@example.com", true },
		Passkey:  func(*http.Request) bool { return true }}
	return r, h, e, creds
}

func dumpConnectorsTable(t *testing.T, db *state.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT name, kind, config, status, detail FROM connectors`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var sb strings.Builder
	for rows.Next() {
		var a, b, c, d, e sql.NullString
		if err := rows.Scan(&a, &b, &c, &d, &e); err != nil {
			t.Fatal(err)
		}
		sb.WriteString(a.String + "|" + b.String + "|" + c.String + "|" + d.String + "|" + e.String + "\n")
	}
	return sb.String()
}

func TestConfigureRejectsSecrets(t *testing.T) {
	r, _, _, _ := newReg(t)
	for _, key := range []string{"token", "Token", "TOKEN", "api_token", "secret", "client_secret", "key", "api_key", "ssh_host_key", "KEY", "password", "Password", "db_PASSWORD", "mytokenx"} {
		err := r.Configure("forgejo", map[string]string{key: secretVal})
		if !errors.Is(err, ErrBadConfig) {
			t.Errorf("key %q: err = %v, want ErrBadConfig", key, err)
		} else if strings.Contains(err.Error(), secretVal) {
			t.Errorf("key %q: error echoes the value", key)
		}
	}
	// One secret-like key poisons the whole request: nothing is stored.
	if err := r.Configure("forgejo", map[string]string{"url": "https://git.example.com", "token": secretVal}); err == nil {
		t.Fatal("mixed body accepted")
	}
	if dump := dumpConnectorsTable(t, r.DB); dump != "" {
		t.Errorf("rejected config was stored: %q", dump)
	}
	// Unknown connector, unknown setting and bad values.
	if err := r.Configure("nope", nil); !errors.Is(err, ErrUnknown) {
		t.Errorf("unknown connector = %v", err)
	}
	if err := r.Configure("forgejo", map[string]string{"colour": "red"}); !errors.Is(err, ErrBadConfig) {
		t.Errorf("unknown setting = %v", err)
	}
	if err := r.Configure("forgejo", map[string]string{"url": "a\nb"}); !errors.Is(err, ErrBadConfig) {
		t.Errorf("newline value = %v", err)
	}
	if err := r.Configure("forgejo", map[string]string{"url": strings.Repeat("x", 600)}); !errors.Is(err, ErrBadConfig) {
		t.Errorf("long value = %v", err)
	}
	if err := r.Configure("satellite:Mac Book", nil); !errors.Is(err, ErrUnknown) {
		t.Errorf("bad satellite name = %v", err)
	}
}

func TestConfigureMergesAndDeletes(t *testing.T) {
	r, _, _, _ := newReg(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(r.Configure("forgejo", map[string]string{"url": "https://git.example.com", "owner": "baton"}))
	must(r.Configure("forgejo", map[string]string{"owner": " acme ", "ssh_url": ""}))
	s, err := r.Get("forgejo")
	must(err)
	if s.Config["url"] != "https://git.example.com" || s.Config["owner"] != "acme" {
		t.Errorf("config = %v", s.Config)
	}
	must(r.Configure("forgejo", map[string]string{"owner": ""}))
	if s, _ = r.Get("forgejo"); s.Config["owner"] != "" {
		t.Errorf("owner not deleted: %v", s.Config)
	}
}

// TestDefaultsStoredWinButConfigPinsForgejoURL: stored settings override
// config defaults, except the Forgejo URL when server.forgejo_url is set:
// the token goes there, so the config file wins and the URL cannot be
// changed through Configure (web or CLI).
func TestDefaultsStoredWinButConfigPinsForgejoURL(t *testing.T) {
	r, _, _, _ := newReg(t)
	// A URL stored before the config pinned it.
	if err := r.Configure("forgejo", map[string]string{"url": "https://old.example.com"}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Server.ForgejoURL, cfg.Server.TelegramChat = "https://git.example.com", "42"
	r.Defaults = DefaultsFromConfig(cfg)
	s, _ := r.Get("forgejo")
	if s.Config["url"] != "https://git.example.com" || s.Config["owner"] != "baton" {
		t.Errorf("config should win for the url: %v", s.Config)
	}
	if err := r.Configure("forgejo", map[string]string{"url": "https://evil.example.com"}); !errors.Is(err, ErrBadConfig) ||
		!strings.Contains(err.Error(), "server.forgejo_url") {
		t.Fatalf("changing a pinned url = %v, want ErrBadConfig naming server.forgejo_url", err)
	}
	if err := r.Configure("forgejo", map[string]string{"owner": "acme"}); err != nil {
		t.Fatal(err)
	}
	if s, _ = r.Get("forgejo"); s.Config["url"] != "https://git.example.com" || s.Config["owner"] != "acme" {
		t.Errorf("stored owner should win, url stay pinned: %v", s.Config)
	}
	if s, _ = r.Get("telegram"); s.Config["chat_id"] != "42" {
		t.Errorf("telegram chat = %v", s.Config)
	}
	// Without server.forgejo_url the URL is a normal setting.
	r2, _, _, _ := newReg(t)
	r2.Defaults = DefaultsFromConfig(config.Default())
	if err := r2.Configure("forgejo", map[string]string{"url": "https://other.example.com"}); err != nil {
		t.Fatal(err)
	}
	if s, _ = r2.Get("forgejo"); s.Config["url"] != "https://other.example.com" {
		t.Errorf("unpinned url = %v", s.Config)
	}
}

// TestListWithoutAccess: in passkey mode (server.identity = "passkey", T-54) the Cloudflare Access connector is
// not used, so it is not listed.
func TestListWithoutAccess(t *testing.T) {
	r, _, _, _ := newReg(t)
	r.NoAccess = true
	for _, s := range r.List() {
		if s.Name == "cloudflare-access" {
			t.Fatal("cloudflare-access listed in passkey mode")
		}
	}
	if len(r.List()) != len(Kinds)-1 {
		t.Fatalf("%d connectors, want every kind but cloudflare-access", len(r.List()))
	}
}

func TestListShape(t *testing.T) {
	r, _, _, creds := newReg(t)
	_ = creds.Set("forgejo-token", secretVal)
	list := r.List()
	var names []string
	for _, s := range list {
		names = append(names, s.Name)
		if s.Config == nil || s.Status != StatusUnset || s.CheckedAt != nil {
			t.Errorf("%s: fresh status = %+v", s.Name, s)
		}
		if s.Kind != s.Name {
			t.Errorf("kind %q for %q", s.Kind, s.Name)
		}
	}
	if got := strings.Join(names, ","); got != strings.Join(Kinds, ",") {
		t.Errorf("names = %s", got)
	}
	byName := map[string]Status{}
	for _, s := range list {
		byName[s.Name] = s
	}
	if !byName["forgejo"].SecretSet || byName["claude"].SecretSet {
		t.Error("SecretSet wrong")
	}
	if byName["forgejo"].SetCommand != "baton connector set forgejo" || byName["brain"].SetCommand != "" ||
		byName["codex"].SetCommand != "codex login --device-auth" {
		t.Errorf("set commands: %q %q %q", byName["forgejo"].SetCommand, byName["brain"].SetCommand, byName["codex"].SetCommand)
	}
	// Stored satellite:<device> connectors are listed after the kinds.
	if err := r.Configure("satellite:macbook", map[string]string{}); err != nil {
		t.Fatal(err)
	}
	list = r.List()
	if last := list[len(list)-1]; last.Name != "satellite:macbook" || last.Kind != "satellite" || last.Config["device"] != "macbook" {
		t.Errorf("satellite entry = %+v", last)
	}
}

type tc struct {
	name   string
	kind   string
	setup  func(t *testing.T, r *Registry, h *fakeHTTP, e *fakeExec, creds *credentials.Memory)
	status string
	detail string // substring
	check  func(t *testing.T, h *fakeHTTP, e *fakeExec)
}

func TestEachKindTest(t *testing.T) {
	cfgOK := func(t *testing.T, r *Registry, kind string, kv map[string]string) {
		t.Helper()
		if err := r.Configure(kind, kv); err != nil {
			t.Fatal(err)
		}
	}
	const certs = `{"keys":[{"kid":"a"},{"kid":"b"}]}`
	tests := []tc{
		{name: "cloudflare ok", kind: "cloudflare-access", status: StatusOK, detail: "2 signing keys",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, _ *credentials.Memory) {
				cfgOK(t, r, "cloudflare-access", map[string]string{"team_domain": "acme.cloudflareaccess.com", "audience": "aud1", "allowed_email": "m@example.com"})
				h.routes["acme.cloudflareaccess.com/cdn-cgi/access/certs"] = fakeResp{200, certs, nil}
			}},
		{name: "cloudflare no keys", kind: "cloudflare-access", status: StatusFailing, detail: "no keys",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, _ *credentials.Memory) {
				cfgOK(t, r, "cloudflare-access", map[string]string{"team_domain": "acme.cloudflareaccess.com", "audience": "aud1", "allowed_email": "m@example.com"})
				h.routes["acme.cloudflareaccess.com/cdn-cgi/access/certs"] = fakeResp{200, `{"keys":[]}`, nil}
			}},
		{name: "cloudflare unset", kind: "cloudflare-access", status: StatusUnset, detail: "missing team_domain"},
		{name: "claude ok", kind: "claude", status: StatusOK, detail: "claude replied: ok",
			setup: func(_ *testing.T, _ *Registry, _ *fakeHTTP, e *fakeExec, c *credentials.Memory) {
				_ = c.Set("claude-token", secretVal)
				e.out["claude"] = "ok"
			},
			check: func(t *testing.T, _ *fakeHTTP, e *fakeExec) {
				c := e.calls[0]
				if c.name != "claude" || strings.Join(c.args, " ") != "-p ok --max-budget-usd 0.05" {
					t.Errorf("call = %+v", c)
				}
				if len(c.env) != 1 || c.env[0] != "CLAUDE_CODE_OAUTH_TOKEN="+secretVal {
					t.Errorf("token must travel in env: %v", c.env)
				}
			}},
		{name: "claude failing echoes secret", kind: "claude", status: StatusFailing, detail: "claude -p failed",
			setup: func(_ *testing.T, _ *Registry, _ *fakeHTTP, e *fakeExec, c *credentials.Memory) {
				_ = c.Set("claude-token", secretVal)
				e.out["claude"] = "auth error: invalid token " + secretVal
				e.err["claude"] = errors.New("exit status 1")
			}},
		{name: "claude unset without token", kind: "claude", status: StatusUnset, detail: "baton connector set claude"},
		{name: "codex ok", kind: "codex", status: StatusOK, detail: "codex exec ran",
			setup: func(t *testing.T, r *Registry, _ *fakeHTTP, e *fakeExec, _ *credentials.Memory) {
				writeAuth(t, r)
				e.out["codex"] = "ok"
			}},
		{name: "codex failing", kind: "codex", status: StatusFailing, detail: "codex exec failed",
			setup: func(t *testing.T, r *Registry, _ *fakeHTTP, e *fakeExec, _ *credentials.Memory) {
				writeAuth(t, r)
				e.err["codex"] = errors.New("exit status 1")
			}},
		{name: "codex not logged in", kind: "codex", status: StatusUnset, detail: "codex login --device-auth"},
		{name: "forgejo ok", kind: "forgejo", status: StatusOK, detail: "valid for owner",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, c *credentials.Memory) {
				_ = c.Set("forgejo-token", secretVal)
				cfgOK(t, r, "forgejo", map[string]string{"url": "https://git.example.com", "ssh_url": "ssh://git@git.example.com/baton/baton.git"})
				h.routes["git.example.com/api/v1/user"] = fakeResp{200, `{"login":"owner"}`, nil}
			},
			check: func(t *testing.T, h *fakeHTTP, e *fakeExec) {
				if got := h.reqs[0].Header.Get("Authorization"); got != "token "+secretVal {
					t.Errorf("auth header = %q", got)
				}
				if c := e.calls[0]; c.name != "git" || strings.Join(c.args, " ") != "ls-remote --heads ssh://git@git.example.com/baton/baton.git" {
					t.Errorf("ls-remote call = %+v", c)
				}
				for _, a := range e.calls[0].args {
					if strings.Contains(a, secretVal) {
						t.Error("secret in argv")
					}
				}
			}},
		{name: "forgejo bad token", kind: "forgejo", status: StatusFailing, detail: "HTTP 401",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, c *credentials.Memory) {
				_ = c.Set("forgejo-token", secretVal)
				cfgOK(t, r, "forgejo", map[string]string{"url": "https://git.example.com"})
				h.routes["git.example.com/api/v1/user"] = fakeResp{401, `{"message":"bad token ` + secretVal + `"}`, nil}
			}},
		{name: "forgejo transport error with token", kind: "forgejo", status: StatusFailing, detail: "GET /user failed",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, c *credentials.Memory) {
				_ = c.Set("forgejo-token", secretVal)
				cfgOK(t, r, "forgejo", map[string]string{"url": "https://git.example.com"})
				h.routes["git.example.com/api/v1/user"] = fakeResp{err: errors.New("dial: connection refused (token " + secretVal + ")")}
			}},
		{name: "forgejo ls-remote fails", kind: "forgejo", status: StatusFailing, detail: "ls-remote failed",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, e *fakeExec, c *credentials.Memory) {
				_ = c.Set("forgejo-token", secretVal)
				cfgOK(t, r, "forgejo", map[string]string{"url": "https://git.example.com", "ssh_url": "ssh://git@git.example.com/baton/baton.git"})
				h.routes["git.example.com/api/v1/user"] = fakeResp{200, `{"login":"owner"}`, nil}
				e.out["git"] = "Permission denied (publickey)."
				e.err["git"] = errors.New("exit status 128")
			}},
		{name: "forgejo host key pinned", kind: "forgejo", status: StatusOK, detail: "host key pinned",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, e *fakeExec, c *credentials.Memory) {
				_ = c.Set("forgejo-token", secretVal)
				cfgOK(t, r, "forgejo", map[string]string{"url": "https://git.example.com", "ssh_url": "ssh://git@git.example.com:2222/baton/baton.git",
					"ssh_host_fp": "SHA256:abcDEF123"})
				h.routes["git.example.com/api/v1/user"] = fakeResp{200, `{"login":"owner"}`, nil}
				e.out["ssh-keygen"] = "# Host [git.example.com]:2222 found: line 1\n[git.example.com]:2222 ED25519 SHA256:abcDEF123 (ED25519)"
			},
			check: func(t *testing.T, _ *fakeHTTP, e *fakeExec) {
				if c := e.calls[0]; c.name != "ssh-keygen" || strings.Join(c.args, " ") != "-F [git.example.com]:2222 -l" {
					t.Errorf("ssh-keygen call = %+v", c)
				}
			}},
		{name: "forgejo host key not in known_hosts", kind: "forgejo", status: StatusFailing, detail: "known_hosts has no key",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, e *fakeExec, c *credentials.Memory) {
				_ = c.Set("forgejo-token", secretVal)
				cfgOK(t, r, "forgejo", map[string]string{"url": "https://git.example.com", "ssh_url": "git@git.example.com:baton/baton.git",
					"ssh_host_fp": "SHA256:abcDEF123"})
				h.routes["git.example.com/api/v1/user"] = fakeResp{200, `{"login":"owner"}`, nil}
				e.out["ssh-keygen"] = "git.example.com ED25519 SHA256:other (ED25519)"
			},
			check: func(t *testing.T, _ *fakeHTTP, e *fakeExec) {
				if c := e.calls[0]; strings.Join(c.args, " ") != "-F git.example.com -l" {
					t.Errorf("ssh-keygen call = %+v", c)
				}
				if len(e.calls) != 1 {
					t.Errorf("git ran against an unpinned host: %+v", e.calls)
				}
			}},
		{name: "forgejo no url", kind: "forgejo", status: StatusUnset, detail: "missing url"},
		{name: "forgejo over http refused", kind: "forgejo", status: StatusFailing, detail: "https",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, c *credentials.Memory) {
				_ = c.Set("forgejo-token", secretVal)
				cfgOK(t, r, "forgejo", map[string]string{"url": "http://git.example.com"})
				h.routes["git.example.com/api/v1/user"] = fakeResp{200, `{"login":"owner"}`, nil}
			},
			check: func(t *testing.T, h *fakeHTTP, _ *fakeExec) {
				if len(h.reqs) != 0 {
					t.Errorf("the token was sent over http: %v", h.reqs[0].URL)
				}
			}},
		{name: "forgejo redirect not followed", kind: "forgejo", status: StatusFailing, detail: "HTTP 302",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, c *credentials.Memory) {
				_ = c.Set("forgejo-token", secretVal)
				cfgOK(t, r, "forgejo", map[string]string{"url": "https://git.example.com"})
				h.routes["git.example.com/api/v1/user"] = fakeResp{302, "", nil}
			},
			check: func(t *testing.T, h *fakeHTTP, _ *fakeExec) {
				if len(h.reqs) != 1 {
					t.Errorf("redirect followed: %d requests", len(h.reqs))
				}
			}},
		// The pin holds only if every known_hosts key for the host is the
		// pinned one: a second, different key would let ssh accept it.
		{name: "forgejo host key pin with a second key", kind: "forgejo", status: StatusFailing, detail: "differs",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, e *fakeExec, c *credentials.Memory) {
				_ = c.Set("forgejo-token", secretVal)
				cfgOK(t, r, "forgejo", map[string]string{"url": "https://git.example.com", "ssh_url": "ssh://git@git.example.com/baton/baton.git",
					"ssh_host_fp": "SHA256:abcDEF123"})
				h.routes["git.example.com/api/v1/user"] = fakeResp{200, `{"login":"owner"}`, nil}
				e.out["ssh-keygen"] = "# Host git.example.com found: line 1\ngit.example.com ED25519 SHA256:abcDEF123 (ED25519)\n" +
					"# Host git.example.com found: line 2\ngit.example.com RSA SHA256:evilKEY999 (RSA)"
			},
			check: func(t *testing.T, _ *fakeHTTP, e *fakeExec) {
				if len(e.calls) != 1 {
					t.Errorf("git ran against a host with a foreign key: %+v", e.calls)
				}
			}},
		{name: "tailscale ok", kind: "tailscale", status: StatusOK, detail: "Baton-VM",
			setup: func(t *testing.T, r *Registry, _ *fakeHTTP, e *fakeExec, _ *credentials.Memory) {
				cfgOK(t, r, "tailscale", map[string]string{"hostname": "baton-vm"})
				e.out["tailscale"] = `{"BackendState":"Running","Self":{"HostName":"Baton-VM"}}`
			}},
		{name: "tailscale stopped", kind: "tailscale", status: StatusFailing, detail: "NeedsLogin",
			setup: func(_ *testing.T, _ *Registry, _ *fakeHTTP, e *fakeExec, _ *credentials.Memory) {
				e.out["tailscale"] = `{"BackendState":"NeedsLogin","Self":{}}`
			}},
		{name: "tailscale wrong host", kind: "tailscale", status: StatusFailing, detail: "want",
			setup: func(t *testing.T, r *Registry, _ *fakeHTTP, e *fakeExec, _ *credentials.Memory) {
				cfgOK(t, r, "tailscale", map[string]string{"hostname": "baton-vm"})
				e.out["tailscale"] = `{"BackendState":"Running","Self":{"HostName":"other"}}`
			}},
		{name: "tailscale exec error", kind: "tailscale", status: StatusFailing, detail: "tailscale status failed",
			setup: func(_ *testing.T, _ *Registry, _ *fakeHTTP, e *fakeExec, _ *credentials.Memory) {
				e.err["tailscale"] = errors.New("executable file not found")
			}},
		{name: "syncthing idle", kind: "syncthing", status: StatusOK, detail: "folder idle",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, c *credentials.Memory) {
				_ = c.Set("syncthing-key", secretVal)
				cfgOK(t, r, "syncthing", map[string]string{"folder_id": "brain-vault"})
				h.routes["127.0.0.1:8384/rest/db/status"] = fakeResp{200, `{"state":"idle","stateChanged":"2026-12-18T09:00:00Z"}`, nil}
			},
			check: func(t *testing.T, h *fakeHTTP, _ *fakeExec) {
				if h.reqs[0].Header.Get("X-API-Key") != secretVal || h.reqs[0].URL.Query().Get("folder") != "brain-vault" {
					t.Errorf("request = %v", h.reqs[0].URL)
				}
			}},
		{name: "syncthing scanning", kind: "syncthing", status: StatusFailing, detail: "scanning",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, c *credentials.Memory) {
				_ = c.Set("syncthing-key", secretVal)
				cfgOK(t, r, "syncthing", map[string]string{"folder_id": "brain-vault"})
				h.routes["127.0.0.1:8384/rest/db/status"] = fakeResp{200, `{"state":"scanning"}`, nil}
			}},
		{name: "syncthing forbidden", kind: "syncthing", status: StatusFailing, detail: "HTTP 403",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, c *credentials.Memory) {
				_ = c.Set("syncthing-key", secretVal)
				cfgOK(t, r, "syncthing", map[string]string{"folder_id": "brain-vault", "url": "https://st.example.com:8384"})
				h.routes["st.example.com:8384/rest/db/status"] = fakeResp{403, secretVal, nil}
			}},
		// The API key goes to the URL: never in clear text to a remote host.
		{name: "syncthing over http refused", kind: "syncthing", status: StatusFailing, detail: "https",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, c *credentials.Memory) {
				_ = c.Set("syncthing-key", secretVal)
				cfgOK(t, r, "syncthing", map[string]string{"folder_id": "brain-vault", "url": "http://st.example.com:8384"})
				h.routes["st.example.com:8384/rest/db/status"] = fakeResp{200, `{"state":"idle"}`, nil}
			},
			check: func(t *testing.T, h *fakeHTTP, _ *fakeExec) {
				if len(h.reqs) != 0 {
					t.Errorf("the key was sent over http: %v", h.reqs[0].URL)
				}
			}},
		{name: "syncthing over http to loopback", kind: "syncthing", status: StatusOK, detail: "folder idle",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, c *credentials.Memory) {
				_ = c.Set("syncthing-key", secretVal)
				cfgOK(t, r, "syncthing", map[string]string{"folder_id": "brain-vault", "url": "http://localhost:8385"})
				h.routes["localhost:8385/rest/db/status"] = fakeResp{200, `{"state":"idle"}`, nil}
			}},
		{name: "brain ok", kind: "brain", status: StatusOK, detail: "present",
			setup: func(t *testing.T, r *Registry, _ *fakeHTTP, _ *fakeExec, _ *credentials.Memory) {
				cfgOK(t, r, "brain", map[string]string{"vault_path": r.Home, "repo_path": mkRepo(t)})
			}},
		{name: "brain missing vault", kind: "brain", status: StatusFailing, detail: "not a directory",
			setup: func(t *testing.T, r *Registry, _ *fakeHTTP, _ *fakeExec, _ *credentials.Memory) {
				cfgOK(t, r, "brain", map[string]string{"vault_path": r.Home + "/nope"})
			}},
		{name: "brain repo not git", kind: "brain", status: StatusFailing, detail: "not a git repository",
			setup: func(t *testing.T, r *Registry, _ *fakeHTTP, _ *fakeExec, _ *credentials.Memory) {
				cfgOK(t, r, "brain", map[string]string{"vault_path": r.Home, "repo_path": t.TempDir()})
			}},
		{name: "telegram ok", kind: "telegram", status: StatusOK, detail: "test message sent",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, c *credentials.Memory) {
				_ = c.Set("telegram-token", "123:"+secretVal)
				cfgOK(t, r, "telegram", map[string]string{"chat_id": "42"})
				h.routes["api.telegram.org/bot123:"+secretVal+"/sendMessage"] = fakeResp{200, `{"ok":true}`, nil}
			},
			check: func(t *testing.T, h *fakeHTTP, _ *fakeExec) {
				if !strings.Contains(h.bodies[0], `"Baton test`) || !strings.Contains(h.bodies[0], `"chat_id":"42"`) {
					t.Errorf("body = %s", h.bodies[0])
				}
			}},
		{name: "telegram rejected", kind: "telegram", status: StatusFailing, detail: "401",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, c *credentials.Memory) {
				_ = c.Set("telegram-token", "123:"+secretVal)
				cfgOK(t, r, "telegram", map[string]string{"chat_id": "42"})
				h.routes["api.telegram.org/bot123:"+secretVal+"/sendMessage"] = fakeResp{401, `{"ok":false,"description":"Unauthorized 123:` + secretVal + `"}`, nil}
			}},
		{name: "telegram transport error", kind: "telegram", status: StatusFailing, detail: "telegram:",
			setup: func(t *testing.T, r *Registry, h *fakeHTTP, _ *fakeExec, c *credentials.Memory) {
				_ = c.Set("telegram-token", "123:"+secretVal)
				cfgOK(t, r, "telegram", map[string]string{"chat_id": "42"})
				h.routes["api.telegram.org/bot123:"+secretVal+"/sendMessage"] = fakeResp{err: errors.New("Post https://api.telegram.org/bot123:" + secretVal + "/sendMessage: EOF")}
			}},
		{name: "telegram unset", kind: "telegram", status: StatusUnset, detail: "missing chat_id"},
		{name: "satellite ok", kind: "satellite", status: StatusOK, detail: "last push 5m0s ago",
			setup: func(t *testing.T, r *Registry, _ *fakeHTTP, _ *fakeExec, _ *credentials.Memory) {
				cfgOK(t, r, "satellite", map[string]string{"device": "macbook"})
				addDevice(t, r, "macbook", epoch.Add(-5*time.Minute), 0)
			}},
		{name: "satellite stale", kind: "satellite", status: StatusFailing, detail: "last push 3h0m0s ago",
			setup: func(t *testing.T, r *Registry, _ *fakeHTTP, _ *fakeExec, _ *credentials.Memory) {
				cfgOK(t, r, "satellite", map[string]string{"device": "macbook"})
				addDevice(t, r, "macbook", epoch.Add(-3*time.Hour), 0)
			}},
		{name: "satellite revoked", kind: "satellite", status: StatusFailing, detail: "no active device",
			setup: func(t *testing.T, r *Registry, _ *fakeHTTP, _ *fakeExec, _ *credentials.Memory) {
				cfgOK(t, r, "satellite", map[string]string{"device": "macbook"})
				addDevice(t, r, "macbook", epoch, 1)
			}},
		{name: "satellite per-device name", kind: "satellite:macbook", status: StatusOK, detail: "last push",
			setup: func(t *testing.T, r *Registry, _ *fakeHTTP, _ *fakeExec, _ *credentials.Memory) {
				addDevice(t, r, "macbook", epoch.Add(-time.Minute), 0)
			}},
		{name: "satellite no device", kind: "satellite", status: StatusFailing, detail: "no device configured"},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			r, h, e, creds := newReg(t)
			if c.setup != nil {
				c.setup(t, r, h, e, creds)
			}
			s := r.Test(context.Background(), c.kind)
			if s.Status != c.status || !strings.Contains(s.Detail, c.detail) {
				t.Fatalf("status %q detail %q, want %q containing %q", s.Status, s.Detail, c.status, c.detail)
			}
			if s.CheckedAt == nil || !s.CheckedAt.Equal(epoch) {
				t.Errorf("CheckedAt = %v", s.CheckedAt)
			}
			noSecret(t, "Test detail", s.Detail)
			// The stored row and a later List agree, and hold no secret either.
			got, err := r.Get(c.kind)
			if err != nil || got.Status != c.status || got.Detail != s.Detail || got.CheckedAt == nil {
				t.Errorf("stored = %+v, %v", got, err)
			}
			noSecret(t, "connectors table", dumpConnectorsTable(t, r.DB))
			for _, ls := range r.List() {
				noSecret(t, "List "+ls.Name, ls.Detail+ls.SetCommand+strings.Join(mapVals(ls.Config), ","))
			}
			for _, call := range e.calls {
				for _, a := range call.args {
					noSecret(t, "argv of "+call.name, a)
				}
			}
			if c.check != nil {
				c.check(t, h, e)
			}
		})
	}
}

func noSecret(t *testing.T, where, s string) {
	t.Helper()
	if strings.Contains(s, secretVal) {
		t.Errorf("%s holds the secret: %q", where, s)
	}
}

func mapVals(m map[string]string) []string {
	var out []string
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func writeAuth(t *testing.T, r *Registry) {
	t.Helper()
	dir := filepath.Join(r.Home, ".codex")
	if err := mkdirAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(filepath.Join(dir, "auth.json"), "{}"); err != nil {
		t.Fatal(err)
	}
}

func mkRepo(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := mkdirAll(filepath.Join(d, ".git")); err != nil {
		t.Fatal(err)
	}
	return d
}

func addDevice(t *testing.T, r *Registry, name string, seen time.Time, revoked int) {
	t.Helper()
	if _, err := r.DB.Exec(`INSERT INTO devices(id, name, token_hash, created, last_seen, revoked) VALUES(?, ?, 'h', 1, ?, ?)`,
		"id-"+name, name, seen.Unix(), revoked); err != nil {
		t.Fatal(err)
	}
}

func TestTestUnknownConnector(t *testing.T) {
	r, _, _, _ := newReg(t)
	if s := r.Test(context.Background(), "nope"); s.Status != StatusFailing {
		t.Errorf("status = %q", s.Status)
	}
}

func TestNotifier(t *testing.T) {
	r, h, _, creds := newReg(t)
	snd := r.Notifier("baton.example.com")
	if err := snd.Send("t", "b"); err == nil {
		t.Fatal("no token must fail")
	}
	_ = creds.Set("telegram-token", "123:"+secretVal)
	if err := snd.Send("t", "b"); err == nil {
		t.Fatal("no chat must fail")
	}
	if err := r.Configure("telegram", map[string]string{"chat_id": "42"}); err != nil {
		t.Fatal(err)
	}
	h.routes["api.telegram.org/bot123:"+secretVal+"/sendMessage"] = fakeResp{200, `{"ok":true}`, nil}
	if err := snd.Send("Review ready", "see https://baton.example.com/x and https://evil.example.org/y"); err != nil {
		t.Fatal(err)
	}
	body := h.bodies[len(h.bodies)-1]
	if !strings.Contains(body, "https://baton.example.com/x") || strings.Contains(body, "evil.example.org") {
		t.Errorf("link filtering: %s", body)
	}
}

func TestDefaultExecEnv(t *testing.T) {
	ctx := WithEnv(WithEnv(context.Background(), "A=1"), "B=2")
	if got := strings.Join(EnvFrom(ctx), ","); got != "A=1,B=2" {
		t.Errorf("env = %q", got)
	}
	out, err := DefaultExec(WithEnv(context.Background(), "BATON_T3=hello"), "sh", "-c", "echo $BATON_T3")
	if err != nil || strings.TrimSpace(string(out)) != "hello" {
		t.Errorf("out = %q, %v", out, err)
	}
}

// A reminder is accepted only while something can deliver it (T-79).
func TestCanNotify(t *testing.T) {
	r, _, _, creds := newReg(t)
	if r.CanNotify("") {
		t.Fatal("nothing is set up")
	}
	if err := creds.Set("telegram-token", "123456789:"+strings.Repeat("A", 35)); err != nil {
		t.Fatal(err)
	}
	if r.CanNotify("") {
		t.Fatal("a token without a chat delivers nothing")
	}
	if err := r.Configure("telegram", map[string]string{"chat_id": "42"}); err != nil {
		t.Fatal(err)
	}
	if !r.CanNotify("") {
		t.Fatal("Telegram is set up")
	}
}
