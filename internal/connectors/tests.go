package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/notify"
)

// The per-kind tests. Each returns ok and a detail line. The detail is passed
// through scrub by the caller, but the tests also avoid building it from
// secrets.

// getJSON GETs u with headers and decodes a JSON body into v.
func (r *Registry) getJSON(ctx context.Context, u string, header map[string]string, v any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, errors.New("bad URL")
	}
	for k, val := range header {
		req.Header.Set(k, val)
	}
	req.Header.Set("Accept", "application/json")
	c := r.http()
	if len(header) > 0 {
		// The headers carry a secret: never forward them to wherever a
		// redirect points.
		cc := *c
		cc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		c = &cc
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if v != nil {
		if err := json.Unmarshal(b, v); err != nil {
			return resp.StatusCode, errors.New("response is not JSON")
		}
	}
	return resp.StatusCode, nil
}

// secretURL is baseURL for a URL a secret is sent to: https, or http only to
// a loopback host.
func secretURL(s string) (string, error) {
	base, err := baseURL(s)
	if err != nil {
		return "", err
	}
	if err := config.CheckHTTPS(base); err != nil {
		return "", errors.New("the secret is sent here, so it must be https (http only to a loopback host)")
	}
	return base, nil
}

// baseURL normalises a host or URL to scheme://host[/path] without a trailing slash.
func baseURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errors.New("not a valid http(s) URL")
	}
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	return strings.TrimRight(u.String(), "/"), nil
}

func testCloudflare(r *Registry, ctx context.Context, in *testInput) (bool, string) {
	base, err := baseURL(in.cfg["team_domain"])
	if err != nil {
		return false, "team_domain: " + err.Error()
	}
	var jwks struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if _, err := r.getJSON(ctx, base+"/cdn-cgi/access/certs", nil, &jwks); err != nil {
		return false, "JWKS fetch failed: " + err.Error()
	}
	if len(jwks.Keys) == 0 {
		return false, "JWKS has no keys"
	}
	return true, fmt.Sprintf("JWKS reachable, %d signing keys; audience and email configured", len(jwks.Keys))
}

func testClaude(r *Registry, ctx context.Context, in *testInput) (bool, string) {
	args := []string{"-p", "ok", "--max-budget-usd", "0.05"}
	if m := in.cfg["default_model"]; m != "" {
		args = append(args, "--model", m)
	}
	// The token goes in the environment, never argv.
	out, err := r.exec()(WithEnv(ctx, "CLAUDE_CODE_OAUTH_TOKEN="+in.secret), "claude", args...)
	if err != nil {
		return false, "claude -p failed: " + firstLine(err, out)
	}
	return true, "claude replied: " + clip(string(out), 80)
}

func testCodex(r *Registry, ctx context.Context, _ *testInput) (bool, string) {
	out, err := r.exec()(ctx, "codex", "exec", "--skip-git-repo-check", "echo ok")
	if err != nil {
		return false, "codex exec failed: " + firstLine(err, out)
	}
	return true, "codex exec ran"
}

func testForgejo(r *Registry, ctx context.Context, in *testInput) (bool, string) {
	base, err := secretURL(in.cfg["url"])
	if err != nil {
		return false, "url: " + err.Error()
	}
	var user struct {
		Login string `json:"login"`
	}
	if _, err := r.getJSON(ctx, base+"/api/v1/user", map[string]string{"Authorization": "token " + in.secret}, &user); err != nil {
		return false, "API GET /user failed: " + err.Error()
	}
	detail := "API token valid for " + user.Login
	if fp := in.cfg["ssh_host_fp"]; fp != "" {
		host, err := knownHostsName(in.cfg["ssh_url"])
		if err != nil {
			return false, detail + "; ssh_host_fp needs ssh_url: " + err.Error()
		}
		// The pin: known_hosts (written by hand, see deploy/README.md) must
		// hold this fingerprint and no other key for the host, since ssh
		// accepts the server if any listed key matches.
		out, err := r.exec()(ctx, "ssh-keygen", "-F", host, "-l")
		if err != nil {
			return false, detail + "; known_hosts has no key for " + host + " with fingerprint " + fp + " (see deploy/README.md)"
		}
		has, other := checkFingerprints(string(out), fp)
		if !has {
			return false, detail + "; known_hosts has no key for " + host + " with fingerprint " + fp + " (see deploy/README.md)"
		}
		if other != "" {
			return false, detail + "; known_hosts has a key for " + host + " that differs from ssh_host_fp: " + other + " (remove it; see deploy/README.md)"
		}
		detail += "; host key pinned"
	}
	if ssh := in.cfg["ssh_url"]; ssh != "" {
		out, err := r.exec()(WithEnv(ctx, "GIT_TERMINAL_PROMPT=0"), "git", "ls-remote", "--heads", ssh)
		if err != nil {
			return false, detail + "; git ls-remote failed: " + firstLine(err, out)
		}
		detail += "; git ls-remote ok"
	} else {
		detail += "; ssh_url not set, git ls-remote skipped"
	}
	return true, detail
}

func testTailscale(r *Registry, ctx context.Context, in *testInput) (bool, string) {
	out, err := r.exec()(ctx, "tailscale", "status", "--json")
	if err != nil {
		return false, "tailscale status failed: " + firstLine(err, out)
	}
	var st struct {
		BackendState string
		Self         struct{ HostName string }
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return false, "tailscale status is not JSON"
	}
	if st.BackendState != "Running" {
		return false, "tailscale is " + st.BackendState
	}
	if h := in.cfg["hostname"]; h != "" && !strings.EqualFold(h, st.Self.HostName) {
		return false, fmt.Sprintf("running as %q, want %q", st.Self.HostName, h)
	}
	return true, "running as " + st.Self.HostName
}

func testSyncthing(r *Registry, ctx context.Context, in *testInput) (bool, string) {
	base, client := "http://127.0.0.1:8384", r
	if u := in.cfg["url"]; strings.HasPrefix(u, "unix://") {
		sock, err := unixSocketPath(u)
		if err != nil {
			return false, "url: " + err.Error()
		}
		base, client = "http://localhost", r.overUnixSocket(sock)
	} else if u != "" {
		b, err := secretURL(u)
		if err != nil {
			return false, "url: " + err.Error()
		}
		base = b
	}
	var st struct {
		State        string    `json:"state"`
		StateChanged time.Time `json:"stateChanged"`
	}
	u := base + "/rest/db/status?folder=" + url.QueryEscape(in.cfg["folder_id"])
	if _, err := client.getJSON(ctx, u, map[string]string{"X-API-Key": in.secret}, &st); err != nil {
		return false, "Syncthing API failed: " + err.Error()
	}
	if st.State != "idle" {
		return false, "folder state " + st.State + ", want idle"
	}
	d := "folder idle"
	if !st.StateChanged.IsZero() {
		d += ", last change " + st.StateChanged.UTC().Format(time.RFC3339)
	}
	return true, d
}

// unixSocketPath is the socket of a unix:///abs/path url (Syncthing's GUI
// on the VM, in a dir only baton can enter): an absolute, clean path and
// nothing else.
func unixSocketPath(u string) (string, error) {
	p := strings.TrimPrefix(u, "unix://")
	if !filepath.IsAbs(p) || filepath.Clean(p) != p || strings.ContainsAny(p, "?#") {
		return "", errors.New("a unix socket url must be unix:///absolute/path")
	}
	return p, nil
}

// overUnixSocket is a copy of r whose HTTP client dials sock for every
// request (the Host stays localhost, which Syncthing's host check accepts).
func (r *Registry) overUnixSocket(sock string) *Registry {
	c := *r.http()
	c.Transport = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
		DisableKeepAlives: true,
	}
	rc := *r
	rc.HTTP = &c
	return &rc
}

func testBrain(_ *Registry, _ context.Context, in *testInput) (bool, string) {
	if fi, err := os.Stat(in.cfg["vault_path"]); err != nil || !fi.IsDir() {
		return false, "vault_path is not a directory"
	}
	if repo := in.cfg["repo_path"]; repo != "" {
		if _, err := os.Stat(filepath.Join(repo, ".git")); err != nil {
			return false, "repo_path is not a git repository"
		}
	}
	return true, "vault and repo present"
}

func testTelegram(r *Registry, _ context.Context, in *testInput) (bool, string) {
	tg := notify.Telegram{Token: in.secret, Chat: in.cfg["chat_id"], HTTP: r.http()}
	if err := tg.Send("Baton test", "Connector test message"); err != nil {
		return false, err.Error()
	}
	return true, "test message sent"
}

// satelliteFresh is how recent a device's last contact must be to be ok.
const satelliteFresh = time.Hour

func testSatellite(r *Registry, _ context.Context, in *testInput) (bool, string) {
	dev := in.cfg["device"]
	if dev == "" {
		return false, "no device configured: baton connector config satellite device=<name>"
	}
	var last int64
	err := r.DB.QueryRow(`SELECT COALESCE(MAX(last_seen), 0) FROM devices WHERE name = ? AND COALESCE(revoked, 0) = 0`, dev).Scan(&last)
	if err != nil {
		return false, "devices table: " + err.Error()
	}
	if last == 0 {
		return false, "no active device named " + dev
	}
	age := r.now().Sub(time.Unix(last, 0)).Round(time.Second)
	if age < 0 {
		age = 0
	}
	if age > satelliteFresh {
		return false, "last push " + age.String() + " ago"
	}
	return true, "last push " + age.String() + " ago"
}

func firstLine(err error, out []byte) string {
	if s := strings.TrimSpace(string(out)); s != "" {
		return clip(s, 160)
	}
	return err.Error()
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// knownHostsName is the known_hosts name of an SSH git URL's host:
// "host" on port 22, "[host]:port" otherwise. It accepts ssh://user@host[:port]/path
// and the scp form user@host:path.
func knownHostsName(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("ssh_url is not set")
	}
	if strings.HasPrefix(raw, "ssh://") {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			return "", errors.New("ssh_url is not a valid ssh:// URL")
		}
		if p := u.Port(); p != "" && p != "22" {
			return "[" + u.Hostname() + "]:" + p, nil
		}
		return u.Hostname(), nil
	}
	hostPart, _, ok := strings.Cut(raw, ":")
	if !ok || strings.Contains(raw, "://") {
		return "", errors.New("ssh_url is neither ssh:// nor user@host:path")
	}
	if _, h, found := strings.Cut(hostPart, "@"); found {
		hostPart = h
	}
	if hostPart == "" {
		return "", errors.New("ssh_url has no host")
	}
	return hostPart, nil
}

// checkFingerprints reads `ssh-keygen -F host -l` output: has reports a key
// with fingerprint fp, other is the first fingerprint of a different key
// ("" if none).
func checkFingerprints(out, fp string) (has bool, other string) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		got := ""
		for _, f := range strings.Fields(line) {
			if strings.HasPrefix(f, "SHA256:") || strings.HasPrefix(f, "MD5:") {
				got = f
				break
			}
		}
		switch {
		case got == fp:
			has = true
		case other == "":
			other = got
			if other == "" {
				other = "(unreadable line)"
			}
		}
	}
	return has, other
}
