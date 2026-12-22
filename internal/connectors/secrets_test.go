package connectors

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const tgToken = "123456789:AAAbbbCCCdddEEEfffGGGhhhIIIjjjKKKlll"

func eventsText(t *testing.T, r *Registry) string {
	t.Helper()
	rows, err := r.DB.Query(`SELECT kind, text FROM events ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var sb strings.Builder
	for rows.Next() {
		var k, x string
		if err := rows.Scan(&k, &x); err != nil {
			t.Fatal(err)
		}
		sb.WriteString(k + ": " + x + "\n")
	}
	return sb.String()
}

func TestSecretAPI(t *testing.T) {
	for _, tc := range []struct {
		name     string
		method   string
		conn     string
		body     string
		identity bool
		want     int
		stored   string // credential that must hold the value afterwards ("" = none checked)
	}{
		{"set telegram", "PUT", "telegram", `{"value":" ` + tgToken + `\n"}`, true, 200, "telegram-token"},
		{"set claude", "PUT", "claude", `{"value":"` + secretVal + `"}`, true, 200, "claude-token"},
		{"no identity", "PUT", "claude", `{"value":"` + secretVal + `"}`, false, 403, ""},
		{"bad telegram format", "PUT", "telegram", `{"value":"` + secretVal + `"}`, true, 400, ""},
		{"spaces inside", "PUT", "claude", `{"value":"two words"}`, true, 400, ""},
		{"empty", "PUT", "claude", `{"value":""}`, true, 400, ""},
		{"age private key", "PUT", "backup", `{"value":"AGE-SECRET-KEY-1QQQ"}`, true, 400, ""},
		{"codex keeps no secret", "PUT", "codex", `{"value":"x"}`, true, 400, ""},
		{"unknown", "PUT", "nope", `{"value":"x"}`, true, 404, ""},
		{"not json", "PUT", "claude", `value`, true, 400, ""},
		{"remove without identity", "DELETE", "claude", ``, false, 403, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, _, creds := newReg(t)
			if !tc.identity {
				r.Identity = nil
			}
			mux := http.NewServeMux()
			r.Routes(mux)
			code, body := apiDo(t, mux, tc.method, "/api/connectors/"+tc.conn+"/secret", tc.body)
			if code != tc.want {
				t.Fatalf("%s = %d %s, want %d", tc.method, code, body, tc.want)
			}
			if strings.Contains(body, secretVal) || strings.Contains(body, tgToken) {
				t.Fatalf("response echoes the secret: %s", body)
			}
			if ev := eventsText(t, r); strings.Contains(ev, secretVal) || strings.Contains(ev, tgToken) {
				t.Fatalf("event holds the secret: %s", ev)
			}
			if tc.stored != "" {
				v, err := creds.Get(tc.stored)
				if err != nil || (v != tgToken && v != secretVal) {
					t.Fatalf("stored %s = %q, %v", tc.stored, v, err)
				}
				var ch SecretChange
				if err := json.Unmarshal([]byte(body), &ch); err != nil || !ch.Connector.SecretSet || ch.Connector.Status != StatusUnset || ch.StoredIn != "memory" || ch.Restart {
					t.Fatalf("change = %+v, %v", ch, err)
				}
				if ev := eventsText(t, r); !strings.Contains(ev, "connector: connector "+tc.conn+": secret "+tc.stored+" set by owner@example.com") {
					t.Fatalf("audit event missing: %q", ev)
				}
			}
			if tc.want != 200 && len(eventsText(t, r)) > 0 {
				t.Fatalf("refused write left an event: %s", eventsText(t, r))
			}
		})
	}
}

func TestRemoveSecretAPI(t *testing.T) {
	r, _, _, creds := newReg(t)
	mux := http.NewServeMux()
	r.Routes(mux)
	_ = creds.Set("claude-token", secretVal)
	// A passing test result must not survive the removal.
	if _, err := r.DB.Exec(`INSERT INTO connectors(name, kind, config, status, checked_at, detail) VALUES('claude','claude','{}','ok',1,'fine')`); err != nil {
		t.Fatal(err)
	}
	code, body := apiDo(t, mux, "DELETE", "/api/connectors/claude/secret", "")
	if code != 200 {
		t.Fatalf("DELETE = %d %s", code, body)
	}
	if creds.Has("claude-token") {
		t.Fatal("secret still set")
	}
	var ch SecretChange
	if err := json.Unmarshal([]byte(body), &ch); err != nil || ch.Connector.SecretSet || ch.Connector.Status != StatusUnset || ch.Connector.Detail != "secret removed" {
		t.Fatalf("change = %+v %v", ch, err)
	}
	if ev := eventsText(t, r); !strings.Contains(ev, "secret claude-token removed by owner@example.com") {
		t.Fatalf("events = %q", ev)
	}
}

func TestStatusCarriesGuide(t *testing.T) {
	r, _, _, _ := newReg(t)
	if err := r.Configure("forgejo", map[string]string{"url": "https://git.example.com/"}); err != nil {
		t.Fatal(err)
	}
	for _, s := range r.List() {
		if s.Guide == nil || s.Guide.Title == "" || s.Guide.Purpose == "" || s.ConfigKeys == nil || s.Pinned == nil {
			t.Errorf("%s: incomplete card data %+v", s.Name, s)
		}
		if k, _ := resolve(s.Name); s.SecretInput != (k.secret != "") {
			t.Errorf("%s: secret_input = %v", s.Name, s.SecretInput)
		}
		for _, l := range s.Guide.Links {
			if strings.Contains(l.URL, "{") || !strings.HasPrefix(l.URL, "https://") {
				t.Errorf("%s: link %q not filled", s.Name, l.URL)
			}
		}
	}
	fg, _ := r.Get("forgejo")
	if len(fg.Guide.Links) != 2 || fg.Guide.Links[0].URL != "https://git.example.com/user/settings/applications" || len(fg.Guide.Scopes) == 0 {
		t.Errorf("forgejo guide = %+v", fg.Guide)
	}
	cx, _ := r.Get("codex")
	if cx.Guide.Login == nil || !strings.Contains(cx.Guide.Login.Command, "codex login --device-auth") || cx.SecretInput {
		t.Errorf("codex guide = %+v", cx.Guide)
	}
	// Without a url the Forgejo links are dropped, not shown broken.
	r2, _, _, _ := newReg(t)
	fg2, _ := r2.Get("forgejo")
	if len(fg2.Guide.Links) != 0 {
		t.Errorf("links without url = %+v", fg2.Guide.Links)
	}
}

func TestTelegramChats(t *testing.T) {
	r, h, _, creds := newReg(t)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return now }
	mux := http.NewServeMux()
	r.Routes(mux)
	code, body := apiDo(t, mux, "POST", "/api/connectors/telegram/chats", "")
	if code != 400 || !strings.Contains(body, "bot token first") {
		t.Fatalf("without token = %d %s", code, body)
	}
	_ = creds.Set("telegram-token", tgToken)
	code, body = apiDo(t, mux, "POST", "/api/connectors/telegram/chats", "")
	if code != 400 || !strings.Contains(body, "no valid word") {
		t.Fatalf("without a word = %d %s", code, body)
	}
	code, body = apiDo(t, mux, "POST", "/api/connectors/telegram/word", "")
	var wr struct{ Word, Expires string }
	if code != 200 || json.Unmarshal([]byte(body), &wr) != nil || !strings.HasPrefix(wr.Word, "baton-") || len(wr.Word) != len("baton-")+8 || wr.Expires != "2026-12-19T10:15:00Z" {
		t.Fatalf("word = %d %s", code, body)
	}
	upd := `{"ok":true,"result":[
		{"update_id":1,"message":{"text":"/start","chat":{"id":7,"type":"private","first_name":"Stranger"}}},
		{"update_id":2,"message":{"text":"` + strings.ToUpper(wr.Word) + `","from":{"id":42,"is_bot":false},"chat":{"id":42,"type":"private","first_name":"Ann","username":"ann"}}},
		{"update_id":3,"channel_post":{"text":"word: ` + wr.Word + `.","chat":{"id":-100,"type":"channel","title":"Ops"}}},
		{"update_id":4,"message":{"text":"` + wr.Word + `x","chat":{"id":9,"type":"private","first_name":"Near miss"}}},
		{"update_id":5,"edited_message":{"text":"` + wr.Word + `","from":{"id":42,"is_bot":false},"chat":{"id":42,"type":"private","first_name":"Ann"}}}]}`
	h.routes["api.telegram.org/bot"+tgToken+"/getUpdates"] = fakeResp{200, upd, nil}
	code, body = apiDo(t, mux, "POST", "/api/connectors/telegram/chats", "")
	if code != 200 {
		t.Fatalf("chats = %d %s", code, body)
	}
	var res struct{ Chats []Chat }
	if err := json.Unmarshal([]byte(body), &res); err != nil || len(res.Chats) != 2 || res.Chats[0].ID != "42" || res.Chats[0].UserID != "42" || res.Chats[1].Title != "Ops" || res.Chats[1].UserID != "" {
		t.Fatalf("chats = %s %v", body, err)
	}
	// A match uses the word up.
	if code, body = apiDo(t, mux, "POST", "/api/connectors/telegram/chats", ""); code != 400 || !strings.Contains(body, "no valid word") {
		t.Fatalf("word reused = %d %s", code, body)
	}
	// No match keeps the word until it expires.
	_, _ = apiDo(t, mux, "POST", "/api/connectors/telegram/word", "")
	if code, body = apiDo(t, mux, "POST", "/api/connectors/telegram/chats", ""); code != 200 || !strings.Contains(body, `"chats":[]`) {
		t.Fatalf("no match = %d %s", code, body)
	}
	now = now.Add(tgWordTTL)
	if code, body = apiDo(t, mux, "POST", "/api/connectors/telegram/chats", ""); code != 400 || !strings.Contains(body, "no valid word") {
		t.Fatalf("expired word = %d %s", code, body)
	}
	// Without the owner's identity neither route answers.
	id := r.Identity
	r.Identity = nil
	for _, p := range []string{"word", "chats"} {
		if code, _ := apiDo(t, mux, "POST", "/api/connectors/telegram/"+p, ""); code != 403 {
			t.Fatalf("%s without identity = %d", p, code)
		}
	}
	r.Identity = id
	_, _ = apiDo(t, mux, "POST", "/api/connectors/telegram/word", "")
	// Errors never carry the token (it is part of the URL).
	h.routes["api.telegram.org/bot"+tgToken+"/getUpdates"] = fakeResp{err: errors.New("Get https://api.telegram.org/bot" + tgToken + "/getUpdates: EOF")}
	code, body = apiDo(t, mux, "POST", "/api/connectors/telegram/chats", "")
	if code != 502 || strings.Contains(body, tgToken) {
		t.Fatalf("error = %d %s", code, body)
	}
}

func fakeKey(seed string) (b64, fp string) {
	blob := []byte("\x00\x00\x00\x0bssh-ed25519" + seed)
	sum := sha256.Sum256(blob)
	return base64.StdEncoding.EncodeToString(blob), "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

func TestHostKeyScanAndPin(t *testing.T) {
	sshd, sshdFP := fakeKey("host-sshd")
	fj, fjFP := fakeKey("forgejo-ssh")
	r, _, _, _ := newReg(t)
	r.Exec = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "ssh-keyscan" {
			return nil, errors.New("unexpected " + name)
		}
		host := args[len(args)-1]
		for i, a := range args {
			if a == "-p" && args[i+1] == "2222" {
				return []byte("[" + host + "]:2222 ssh-ed25519 " + fj + "\n"), nil
			}
		}
		return []byte("# comment\n" + host + " ssh-ed25519 " + sshd + "\n"), nil
	}
	if err := r.Configure("forgejo", map[string]string{"url": "https://git.example.com", "owner": "team"}); err != nil {
		t.Fatal(err)
	}
	kh := filepath.Join(r.Home, ".ssh", "known_hosts")
	if err := os.MkdirAll(filepath.Dir(kh), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kh, []byte("other.example.com ssh-ed25519 AAAA\n[git.example.com]:2222 ssh-rsa OLDKEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	r.Routes(mux)
	// Scan with the fingerprint pasted without its prefix: port 2222 matches.
	code, body := apiDo(t, mux, "POST", "/api/connectors/forgejo/host-key/scan", `{"fingerprint":"`+strings.TrimPrefix(fjFP, "SHA256:")+`"}`)
	var scan struct {
		Host string
		Keys []HostKey
	}
	if code != 200 || json.Unmarshal([]byte(body), &scan) != nil || scan.Host != "git.example.com" || len(scan.Keys) != 2 {
		t.Fatalf("scan = %d %s", code, body)
	}
	if scan.Keys[0].Fingerprint != sshdFP || scan.Keys[0].Matches || scan.Keys[1].Fingerprint != fjFP || !scan.Keys[1].Matches {
		t.Fatalf("keys = %+v", scan.Keys)
	}
	// Pinning the port that does not match is refused and writes nothing.
	code, body = apiDo(t, mux, "POST", "/api/connectors/forgejo/host-key/pin", `{"port":22,"fingerprint":"`+fjFP+`"}`)
	if code != 400 {
		t.Fatalf("pin wrong port = %d %s", code, body)
	}
	if b, _ := os.ReadFile(kh); strings.Contains(string(b), fj) {
		t.Fatal("known_hosts written for a mismatch")
	}
	code, body = apiDo(t, mux, "POST", "/api/connectors/forgejo/host-key/pin", `{"port":2222,"fingerprint":"`+fjFP+`"}`)
	var st Status
	if code != 200 || json.Unmarshal([]byte(body), &st) != nil {
		t.Fatalf("pin = %d %s", code, body)
	}
	if st.Config["ssh_host_fp"] != fjFP || st.Config["ssh_url"] != "ssh://git@git.example.com:2222/team/ssh-check.git" {
		t.Fatalf("config = %v", st.Config)
	}
	b, _ := os.ReadFile(kh)
	want := "other.example.com ssh-ed25519 AAAA\n[git.example.com]:2222 ssh-ed25519 " + fj + "\n"
	if string(b) != want {
		t.Fatalf("known_hosts = %q, want %q", b, want)
	}
	if fi, _ := os.Stat(kh); fi.Mode().Perm() != 0o600 {
		t.Fatalf("known_hosts mode %v", fi.Mode().Perm())
	}
	if ev := eventsText(t, r); !strings.Contains(ev, "host key "+fjFP+" of [git.example.com]:2222 pinned by owner@example.com") {
		t.Fatalf("events = %q", ev)
	}
	// An ssh_url on the same host but the other port follows the pinned port.
	if err := r.Configure("forgejo", map[string]string{"ssh_url": "ssh://git@git.example.com:22/team/ssh-check.git"}); err != nil {
		t.Fatal(err)
	}
	code, body = apiDo(t, mux, "POST", "/api/connectors/forgejo/host-key/pin", `{"port":2222,"fingerprint":"`+fjFP+`"}`)
	if code != 200 || json.Unmarshal([]byte(body), &st) != nil || st.Config["ssh_url"] != "ssh://git@git.example.com:2222/team/ssh-check.git" {
		t.Fatalf("re-pin = %d %s", code, body)
	}
	// Only the configured Forgejo host is scanned: any other host (or option
	// lookalike) is refused before ssh-keyscan runs.
	r.Exec = func(_ context.Context, name string, args ...string) ([]byte, error) {
		t.Fatalf("ssh-keyscan ran for a refused host: %v", args)
		return nil, nil
	}
	for _, host := range []string{"-oProxyCommand=x", "other.example.com", "169.254.169.254"} {
		for _, route := range []string{"scan", "pin"} {
			code, body := apiDo(t, mux, "POST", "/api/connectors/forgejo/host-key/"+route, `{"host":"`+host+`","port":22,"fingerprint":"x"}`)
			if code != 400 || !strings.Contains(body, "only the configured Forgejo host") {
				t.Fatalf("%s %s = %d %s", route, host, code, body)
			}
		}
	}
}

func TestForgejoSSHKey(t *testing.T) {
	r, _, _, _ := newReg(t)
	var argv []string
	r.Exec = func(_ context.Context, name string, args ...string) ([]byte, error) {
		argv = append([]string{name}, args...)
		f := args[len(args)-1]
		if err := os.WriteFile(f, []byte("PRIVATE"), 0o600); err != nil {
			return nil, err
		}
		return nil, os.WriteFile(f+".pub", []byte("ssh-ed25519 AAAAC3Nz baton@vm\n"), 0o644)
	}
	mux := http.NewServeMux()
	r.Routes(mux)
	code, body := apiDo(t, mux, "POST", "/api/connectors/forgejo/ssh-key", "")
	var k SSHKey
	if code != 200 || json.Unmarshal([]byte(body), &k) != nil || !k.Created || k.PublicKey != "ssh-ed25519 AAAAC3Nz baton@vm" {
		t.Fatalf("ssh-key = %d %s", code, body)
	}
	if strings.Contains(body, "PRIVATE") || argv[0] != "ssh-keygen" || !strings.Contains(strings.Join(argv, " "), "-t ed25519 -N  -C") {
		t.Fatalf("argv = %q body = %s", argv, body)
	}
	// Second call reuses the key.
	argv = nil
	code, body = apiDo(t, mux, "POST", "/api/connectors/forgejo/ssh-key", "")
	if code != 200 || argv != nil || !strings.Contains(body, `"created":false`) {
		t.Fatalf("reuse = %d %s %v", code, body, argv)
	}
}

func TestBackupConnector(t *testing.T) {
	recipient := "age1" + strings.Repeat("q", 58)
	dir := t.TempDir()
	r, _, _, creds := newReg(t)
	r.Defaults = map[string]map[string]string{"backup": {"dir": dir}}
	ctx := context.Background()
	if s := r.Test(ctx, "backup"); s.Status != StatusUnset {
		t.Fatalf("no recipient = %+v", s)
	}
	_ = creds.Set("backup-age-recipient", recipient)
	if s := r.Test(ctx, "backup"); s.Status != StatusFailing || !strings.Contains(s.Detail, "not a clone") {
		t.Fatalf("no clone = %+v", s)
	}
	_ = os.Mkdir(filepath.Join(dir, ".git"), 0o700)
	if s := r.Test(ctx, "backup"); s.Status != StatusFailing || !strings.Contains(s.Detail, "no backup yet") {
		t.Fatalf("no backup = %+v", s)
	}
	f := filepath.Join(dir, "baton-20261218T020000Z.age")
	_ = os.WriteFile(f, []byte("x"), 0o600)
	_ = os.Chtimes(f, epoch.Add(-48*time.Hour), epoch.Add(-48*time.Hour))
	if s := r.Test(ctx, "backup"); s.Status != StatusFailing || !strings.Contains(s.Detail, "old") {
		t.Fatalf("stale = %+v", s)
	}
	_ = os.Chtimes(f, epoch.Add(-2*time.Hour), epoch.Add(-2*time.Hour))
	if s := r.Test(ctx, "backup"); s.Status != StatusOK {
		t.Fatalf("fresh = %+v", s)
	}
	if _, err := SecretFor("backup"); err != nil {
		t.Fatalf("baton connector set backup: %v", err)
	}
}

func TestNormFP(t *testing.T) {
	for in, want := range map[string]string{
		"SHA256:abc":                      "SHA256:abc",
		"abc=":                            "SHA256:abc",
		" 256 SHA256:abc host (ED25519) ": "SHA256:abc",
		"":                                "",
	} {
		if got := normFP(in); got != want {
			t.Errorf("normFP(%q) = %q, want %q", in, got, want)
		}
	}
}

// A TOTP or recovery-code session (no passkey) may test and look, but not
// change what Baton trusts or where it sends things.
func TestWritesNeedPasskey(t *testing.T) {
	r, _, _, creds := newReg(t)
	r.Passkey = func(*http.Request) bool { return false }
	mux := http.NewServeMux()
	r.Routes(mux)
	for _, c := range []struct{ method, path, body string }{
		{"PUT", "/api/connectors/claude/secret", `{"value":"` + secretVal + `"}`},
		{"DELETE", "/api/connectors/claude/secret", ""},
		{"POST", "/api/connectors/telegram", `{"chat_id":"1"}`},
		{"POST", "/api/connectors/forgejo/ssh-key", ""},
		{"POST", "/api/connectors/forgejo/host-key/pin", `{"host":"git.example","port":22,"fingerprint":"SHA256:x"}`},
		{"POST", "/api/connectors/forgejo/host-key/scan", `{"fingerprint":"SHA256:x"}`},
	} {
		code, body := apiDo(t, mux, c.method, c.path, c.body)
		if code != http.StatusForbidden || !strings.Contains(body, "passkey") {
			t.Errorf("%s %s = %d %s, want 403 naming the passkey", c.method, c.path, code, body)
		}
	}
	if creds.Has("claude-token") {
		t.Fatal("secret stored without a passkey session")
	}
	r.Passkey = nil // unwired: fail closed
	if code, _ := apiDo(t, mux, "PUT", "/api/connectors/claude/secret", `{"value":"`+secretVal+`"}`); code != http.StatusForbidden {
		t.Fatalf("nil Passkey = %d, want 403", code)
	}
}

// Every secret change alerts the owner, without the value; the Telegram token is
// warned about over the old token, before it is replaced.
func TestSecretChangeAlerts(t *testing.T) {
	r, _, _, creds := newReg(t)
	var got []string
	r.Alert = func(title, body string) {
		old, _ := creds.Get("telegram-token")
		got = append(got, title+"|"+body+"|old="+old)
	}
	mux := http.NewServeMux()
	r.Routes(mux)
	_ = creds.Set("telegram-token", "111111:"+strings.Repeat("a", 35))
	newTok := "222222:" + strings.Repeat("b", 35)
	if code, body := apiDo(t, mux, "PUT", "/api/connectors/telegram/secret", `{"value":"`+newTok+`"}`); code != 200 {
		t.Fatalf("PUT = %d %s", code, body)
	}
	if code, body := apiDo(t, mux, "PUT", "/api/connectors/claude/secret", `{"value":"`+secretVal+`"}`); code != 200 {
		t.Fatalf("PUT = %d %s", code, body)
	}
	if len(got) != 2 {
		t.Fatalf("alerts = %q", got)
	}
	if !strings.Contains(got[0], "telegram-token") || !strings.HasSuffix(got[0], "old=111111:"+strings.Repeat("a", 35)) {
		t.Fatalf("telegram alert not sent before the swap: %q", got[0])
	}
	for _, a := range got {
		a, _, _ = strings.Cut(a, "|old=") // the alert text only
		if strings.Contains(a, newTok) || strings.Contains(a, secretVal) {
			t.Fatalf("alert carries a new value: %q", a)
		}
	}
}

// Every registered kind has its own guide (no generic fallback), and the
// engine kinds land in the Setup view's engine step.
func TestEveryKindHasAGuide(t *testing.T) {
	for _, name := range Kinds {
		k := kinds[name]
		g, ok := guides[k.name]
		if !ok || g.Category == "" || g.Purpose == "" {
			t.Errorf("kind %s has no guide", name)
		}
		if k.secret != "" && g.SecretLabel == "" {
			t.Errorf("kind %s takes a secret but its guide has no SecretLabel", name)
		}
	}
	for _, name := range []string{"claude", "codex", "gemini", "deepseek", "openrouter", "google-login", "antigravity"} {
		if guides[name].Category != "engine" {
			t.Errorf("%s: category %q, want engine", name, guides[name].Category)
		}
	}
}

// hashedKH is a HashKnownHosts entry for name with the given salt.
func hashedKH(name string, salt []byte) string {
	m := hmac.New(sha1.New, salt)
	m.Write([]byte(name))
	return "|1|" + base64.StdEncoding.EncodeToString(salt) + "|" + base64.StdEncoding.EncodeToString(m.Sum(nil))
}

func TestWriteKnownHostDropsHashedEntries(t *testing.T) {
	r, _, _, _ := newReg(t)
	kh := filepath.Join(r.Home, ".ssh", "known_hosts")
	if err := os.MkdirAll(filepath.Dir(kh), 0o700); err != nil {
		t.Fatal(err)
	}
	name := "[git.example.com]:2222"
	old := strings.Join([]string{
		hashedKH(name, []byte("salt-one-twenty-b")) + " ssh-ed25519 OLDHASHED",           // same host, hashed: goes
		hashedKH("git.example.com", []byte("salt-two-twenty-b")) + " ssh-ed25519 PORT22", // port 22 entry: stays
		hashedKH("other.example.com", []byte("salt-3-twenty-b")) + " ssh-ed25519 OTHER",  // another host: stays
		"|1|not-base64!|x ssh-ed25519 BROKEN",                                            // unparsable: stays
		"@revoked " + name + " ssh-ed25519 REVOKED",                                      // marker line: stays
		"other.example.com," + name + " ssh-rsa PLAINOLD",                                // plain, same host: goes
	}, "\n") + "\n"
	if err := os.WriteFile(kh, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.writeKnownHost(name, "ssh-ed25519 NEWKEY"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(kh)
	got := string(b)
	for _, gone := range []string{"OLDHASHED", "PLAINOLD"} {
		if strings.Contains(got, gone) {
			t.Errorf("%s still in known_hosts:\n%s", gone, got)
		}
	}
	for _, kept := range []string{"PORT22", "OTHER", "BROKEN", "REVOKED", name + " ssh-ed25519 NEWKEY"} {
		if !strings.Contains(got, kept) {
			t.Errorf("%s missing from known_hosts:\n%s", kept, got)
		}
	}
}

func TestWatchedSettingsAlertAndAudit(t *testing.T) {
	r, _, _, _ := newReg(t)
	if err := r.Configure("telegram", map[string]string{"chat_id": "111"}); err != nil {
		t.Fatal(err)
	}
	var got []string
	r.Alert = func(title, body string) {
		s, _ := r.Get("telegram")
		got = append(got, title+"|"+body+"|chat="+s.Config["chat_id"]) // the chat the alert goes to
	}
	mux := http.NewServeMux()
	r.Routes(mux)
	for _, c := range []struct{ name, body string }{
		{"telegram", `{"chat_id":"222"}`},
		{"telegram", `{"chat_id":" 222 "}`}, // unchanged: no alert, no value audit
		{"backup", `{"dir":"/mnt/elsewhere"}`},
		{"forgejo", `{"owner":"team"}`}, // not watched
	} {
		if code, body := apiDo(t, mux, "POST", "/api/connectors/"+c.name, c.body); code != 200 {
			t.Fatalf("POST %s = %d %s", c.name, code, body)
		}
	}
	if len(got) != 2 {
		t.Fatalf("alerts = %q", got)
	}
	if !strings.Contains(got[0], "chat_id is being changed by owner@example.com") || !strings.HasSuffix(got[0], "|chat=111") {
		t.Fatalf("chat_id alert not sent to the old chat first: %q", got[0])
	}
	if !strings.Contains(got[1], `dir "`) || !strings.Contains(got[1], `-> "/mnt/elsewhere"`) {
		t.Fatalf("backup alert = %q", got[1])
	}
	ev := eventsText(t, r)
	for _, want := range []string{
		`connector telegram: chat_id changed from "111" to "222" by owner@example.com`,
		`connector backup: dir changed from "`,
		`to "/mnt/elsewhere" by owner@example.com`,
		`connector forgejo: settings owner changed by owner@example.com`,
	} {
		if !strings.Contains(ev, want) {
			t.Errorf("events lack %q:\n%s", want, ev)
		}
	}
	if strings.Count(ev, "chat_id changed from") != 1 {
		t.Errorf("unchanged chat_id audited as a change:\n%s", ev)
	}
}

// wireString is one length-prefixed string of the SSH wire format.
func wireString(b []byte) []byte {
	n := len(b)
	return append([]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}, b...)
}

// wireKey builds the base64 blob of a public key of typ; parts follow the
// type name. The bytes are not a valid key, only well-formed wire data.
func wireKey(typ string, parts ...[]byte) (b64, fp string) {
	blob := wireString([]byte(typ))
	for _, p := range parts {
		blob = append(blob, wireString(p)...)
	}
	sum := sha256.Sum256(blob)
	return base64.StdEncoding.EncodeToString(blob), "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// rsaKey is an ssh-rsa blob whose modulus has exactly bits bits (with the
// leading zero byte of an mpint when the top bit is set).
func rsaKey(bits int, seed byte) (b64, fp string) {
	n := make([]byte, (bits+7)/8)
	for i := range n {
		n[i] = seed
	}
	n[0] = 1 << ((bits - 1) % 8)
	if n[0] == 0x80 {
		n = append([]byte{0}, n...)
	}
	return wireKey("ssh-rsa", []byte{1, 0, 1}, n)
}

func TestScanHostKeyTypes(t *testing.T) {
	ed, edFP := fakeKey("ed")
	ec, ecFP := wireKey("ecdsa-sha2-nistp256", []byte("nistp256"), []byte("point"))
	ec521, _ := wireKey("ecdsa-sha2-nistp521", []byte("nistp521"), []byte("point"))
	rsa4096, rsa4096FP := rsaKey(4096, 7)
	rsa3072, _ := rsaKey(3072, 9)
	rsa3071, _ := rsaKey(3071, 9)
	rsa2048, rsa2048FP := rsaKey(2048, 9)
	dss, _ := wireKey("ssh-dss", []byte("p"), []byte("q"))
	liar, _ := rsaKey(4096, 5) // an rsa blob under an ed25519 label

	line := func(typ, key string) string { return "git.example.com " + typ + " " + key + "\n" }
	cases := []struct {
		name     string
		out      string
		want     string
		wantType string
		wantFP   string
		bits     int
		matches  bool
		errPart  string
	}{
		{name: "ed25519 beats ecdsa and rsa", out: line("ssh-rsa", rsa4096) + line("ecdsa-sha2-nistp256", ec) + line("ssh-ed25519", ed), wantType: "ssh-ed25519", wantFP: edFP},
		{name: "ecdsa beats rsa", out: line("ssh-rsa", rsa4096) + line("ecdsa-sha2-nistp256", ec), wantType: "ecdsa-sha2-nistp256", wantFP: ecFP},
		{name: "forgejo: rsa 4096 only", out: line("ssh-rsa", rsa4096), want: rsa4096FP, wantType: "ssh-rsa", wantFP: rsa4096FP, bits: 4096, matches: true},
		{name: "pasted rsa fingerprint wins over a preferred type", out: line("ssh-ed25519", ed) + line("ssh-rsa", rsa4096), want: rsa4096FP, wantType: "ssh-rsa", wantFP: rsa4096FP, bits: 4096, matches: true},
		{name: "rsa 3072 is enough", out: line("ssh-rsa", rsa3072), wantType: "ssh-rsa", bits: 3072},
		{name: "rsa 3071 is refused", out: line("ssh-rsa", rsa3071), errPart: "rsa 3071 bits"},
		{name: "pasted fingerprint of a weak rsa key says why", out: line("ssh-rsa", rsa2048) + line("ssh-ed25519", ed), want: rsa2048FP, errPart: "the key with that fingerprint is too weak (rsa 2048 bits"},
		{name: "a later weak key does not hide that the pasted one is weak", out: line("ssh-rsa", rsa2048) + line("ssh-rsa", rsa3071), want: rsa2048FP, errPart: "the key with that fingerprint is too weak (rsa 2048 bits"},
		{name: "rsa 2048 is refused", out: line("ssh-rsa", rsa2048), errPart: "rsa 2048 bits"},
		{name: "weak rsa is skipped for a strong key", out: line("ssh-rsa", rsa2048) + line("ecdsa-sha2-nistp256", ec), wantType: "ecdsa-sha2-nistp256", wantFP: ecFP},
		{name: "ssh-dss is refused", out: line("ssh-dss", dss), errPart: "no usable host key"},
		{name: "ecdsa 521 is accepted", out: line("ecdsa-sha2-nistp521", ec521), wantType: "ecdsa-sha2-nistp521"},
		{name: "blob that is not its label is ignored", out: line("ssh-ed25519", liar), errPart: "no usable host key"},
		{name: "garbage and comments", out: "# git.example.com:22 SSH-2.0-x\nnot a key line\ngit.example.com ssh-ed25519 !!!\n", errPart: "no usable host key"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, _, _, _ := newReg(t)
			r.Exec = func(_ context.Context, name string, args ...string) ([]byte, error) {
				if strings.Join(args, " ") != "-T 8 -p "+args[3]+" -t ed25519,ecdsa,rsa git.example.com" {
					t.Errorf("ssh-keyscan args = %v", args)
				}
				return []byte(c.out), nil
			}
			keys, err := r.ScanHostKeys(context.Background(), "git.example.com", c.want)
			if err != nil || len(keys) != 2 {
				t.Fatalf("keys = %+v, err %v", keys, err)
			}
			k := keys[0]
			if c.errPart != "" {
				if k.Fingerprint != "" || !strings.Contains(k.Error, c.errPart) {
					t.Fatalf("key = %+v, want error with %q", k, c.errPart)
				}
				return
			}
			if k.Error != "" || k.Type != c.wantType || k.Bits != c.bits || k.Matches != c.matches || (c.wantFP != "" && k.Fingerprint != c.wantFP) {
				t.Fatalf("key = %+v, want type %s bits %d matches %v fp %s", k, c.wantType, c.bits, c.matches, c.wantFP)
			}
		})
	}
}

// Forgejo's built-in SSH offers only rsa: the scan shows it and a pin writes
// exactly that key into known_hosts and the connector test accepts it.
func TestPinRSAHostKey(t *testing.T) {
	rsa, rsaFP := rsaKey(4096, 3)
	r, _, _, _ := newReg(t)
	r.Exec = func(_ context.Context, name string, args ...string) ([]byte, error) {
		for i, a := range args {
			if a == "-p" && args[i+1] == "2222" {
				return []byte("[git.example.com]:2222 ssh-rsa " + rsa + "\n"), nil
			}
		}
		return nil, errors.New("connection refused")
	}
	if err := r.Configure("forgejo", map[string]string{"url": "https://git.example.com", "owner": "team"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.PinHostKey(context.Background(), "git.example.com", 2222, rsaFP, "alex@example.com"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(r.Home, ".ssh", "known_hosts"))
	if want := "[git.example.com]:2222 ssh-rsa " + rsa + "\n"; string(b) != want {
		t.Fatalf("known_hosts = %q, want %q", b, want)
	}
	if hasKey, other := checkFingerprints("# Host [git.example.com]:2222 found: line 1\n[git.example.com]:2222 RSA "+rsaFP+" (RSA)", rsaFP); !hasKey || other != "" {
		t.Fatalf("connector test rejects an rsa pin: %v %q", hasKey, other)
	}
}

func TestTelegramLink(t *testing.T) {
	r, _, _, creds := newReg(t)
	if _, err := r.TelegramLink(); err == nil || !strings.Contains(err.Error(), "token") {
		t.Fatalf("without a token: %v", err)
	}
	_ = creds.Set("telegram-token", tgToken)
	if _, err := r.TelegramLink(); err == nil || strings.Contains(err.Error(), tgToken) || !strings.Contains(err.Error(), "chat_id") {
		t.Fatalf("without a chat: %v", err)
	}
	if err := r.Configure("telegram", map[string]string{"chat_id": "-100123", "user_id": "77"}); err != nil {
		t.Fatal(err)
	}
	l, err := r.TelegramLink()
	if err != nil || l.Token != tgToken || l.Chat != -100123 || l.User != 77 {
		t.Fatalf("link = %+v %v", l, err)
	}
	// A private chat has no user id recorded.
	_ = r.Configure("telegram", map[string]string{"chat_id": "42", "user_id": ""})
	if l, err = r.TelegramLink(); err != nil || l.Chat != 42 || l.User != 0 {
		t.Fatalf("private link = %+v %v", l, err)
	}
	for _, bad := range []map[string]string{{"chat_id": "@channel"}, {"chat_id": "42", "user_id": "me"}} {
		_ = r.Configure("telegram", bad)
		if _, err := r.TelegramLink(); err == nil || strings.Contains(err.Error(), tgToken) {
			t.Fatalf("link with %v: %v", bad, err)
		}
	}
	// The word state is visible to the poller.
	_ = r.Configure("telegram", map[string]string{"chat_id": "42", "user_id": ""})
	if r.TelegramWordActive() {
		t.Fatal("a word is active before one was issued")
	}
	if _, _, err := r.TelegramWord(); err != nil || !r.TelegramWordActive() {
		t.Fatalf("word active = %v %v", r.TelegramWordActive(), err)
	}
}

// TestTelegramChatsListsEverySender: two people sending the word in one group are two entries, each
// with a name, never one silently picked; discovery names its own update kinds.
func TestTelegramChatsListsEverySender(t *testing.T) {
	r, h, _, creds := newReg(t)
	mux := http.NewServeMux()
	r.Routes(mux)
	_ = creds.Set("telegram-token", tgToken)
	_, body := apiDo(t, mux, "POST", "/api/connectors/telegram/word", "")
	var wr struct{ Word string }
	if err := json.Unmarshal([]byte(body), &wr); err != nil {
		t.Fatal(err)
	}
	h.routes["api.telegram.org/bot"+tgToken+"/getUpdates"] = fakeResp{200, `{"ok":true,"result":[
		{"update_id":1,"message":{"text":"` + wr.Word + `","from":{"id":11,"is_bot":false,"first_name":"Ann","last_name":"Old","username":"ann"},"chat":{"id":-5,"type":"group","title":"Family"}}},
		{"update_id":2,"message":{"text":"` + wr.Word + `","from":{"id":22,"is_bot":false,"first_name":"Bob"},"chat":{"id":-5,"type":"group","title":"Family"}}},
		{"update_id":3,"message":{"text":"` + wr.Word + `","from":{"id":22,"is_bot":false,"first_name":"Bob"},"chat":{"id":-5,"type":"group","title":"Family"}}}]}`, nil}
	code, body := apiDo(t, mux, "POST", "/api/connectors/telegram/chats", "")
	var res struct{ Chats []Chat }
	if code != 200 || json.Unmarshal([]byte(body), &res) != nil || len(res.Chats) != 2 {
		t.Fatalf("chats = %d %s", code, body)
	}
	if res.Chats[0].UserID != "22" || res.Chats[0].Sender != "Bob" || res.Chats[1].UserID != "11" || res.Chats[1].Sender != "Ann Old @ann" {
		t.Fatalf("senders = %+v", res.Chats)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if q := h.reqs[len(h.reqs)-1].URL.Query().Get("allowed_updates"); q != `["message","edited_message","channel_post"]` {
		t.Fatalf("allowed_updates = %q", q)
	}
}
