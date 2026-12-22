package notify

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"baton/internal/config"
)

func TestTelegramSendAndTruncate(t *testing.T) {
	var gotPath string
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	tg := Telegram{Token: "123:tok", Chat: "42", HTTP: srv.Client(), Host: "baton.example.com", BaseURL: srv.URL}

	if err := tg.Send("Review ready", "baton T-1 see https://baton.example.com/review/T-1 now"); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/bot123:tok/sendMessage" {
		t.Errorf("path = %q", gotPath)
	}
	if got["chat_id"] != "42" || got["text"] != "Review ready\nbaton T-1 see https://baton.example.com/review/T-1 now" {
		t.Errorf("payload = %v", got)
	}
	if _, set := got["parse_mode"]; set {
		t.Error("text only: no parse_mode")
	}

	// Truncation is by runes, valid UTF-8, at most 500 characters.
	if err := tg.Send("t", strings.Repeat("é", 900)); err != nil {
		t.Fatal(err)
	}
	text := got["text"].(string)
	if n := utf8.RuneCountInString(text); n != 500 || !utf8.ValidString(text) {
		t.Errorf("text has %d runes", n)
	}
}

func TestTelegramLinks(t *testing.T) {
	tg := Telegram{Host: "baton.example.com"}
	tests := []struct{ body, want string }{
		{"open https://baton.example.com/x ok", "open https://baton.example.com/x ok"},
		{"open https://baton.example.com ok", "open https://baton.example.com ok"},
		{"https://evil.com/a", "[link removed]"},
		{"http://baton.example.com/a", "[link removed]"},
		{"https://baton.example.com.evil.com/a", "[link removed]"},
		{"see www.evil.com now", "see [link removed] now"},
		{"x ftp://h/p y", "x [link removed] y"},
		{"ctrl\x00\x07 chars", "ctrl chars"},
	}
	for _, tc := range tests {
		if got := tg.Format("", tc.body); got != tc.want {
			t.Errorf("Format(%q) = %q, want %q", tc.body, got, tc.want)
		}
	}
	if got := (Telegram{}).Format("", "https://baton.example.com/x"); got != "[link removed]" {
		t.Errorf("no host: %q", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTelegramErrorsNeverHoldToken(t *testing.T) {
	const tok = "999:SECRETTOKEN"
	// Transport error: net/http puts the URL (with the token) in the error.
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("dial " + r.URL.String() + ": refused")
	})}
	err := Telegram{Token: tok, Chat: "1", HTTP: hc}.Send("t", "b")
	if err == nil || strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Fatalf("transport error = %v", err)
	}
	// API error echoing the token in its description.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"ok":false,"description":"Unauthorized bot` + tok + `"}`))
	}))
	defer srv.Close()
	err = Telegram{Token: tok, Chat: "1", HTTP: srv.Client(), BaseURL: srv.URL}.Send("t", "b")
	if err == nil || strings.Contains(err.Error(), "SECRETTOKEN") || !strings.Contains(err.Error(), "401") {
		t.Fatalf("api error = %v", err)
	}
	if err := (Telegram{}).Send("t", "b"); err == nil {
		t.Error("missing token and chat accepted")
	}
}

func TestForRole(t *testing.T) {
	tg := SenderFunc(func(string, string) error { return errors.New("tg") })
	if err := For(config.RoleServer, tg).Send("a", "b"); err == nil || err.Error() != "tg" {
		t.Errorf("server role = %v", err)
	}
	fakeOsascript(t, 0)
	for _, role := range []string{config.RoleLocal, config.RoleSatellite, ""} {
		if err := For(role, tg).Send("a", "b"); err != nil {
			t.Errorf("role %q should use osascript: %v", role, err)
		}
	}
	fakeOsascript(t, 0)
	if err := For(config.RoleServer, nil).Send("a", "b"); err != nil {
		t.Errorf("server without telegram falls back: %v", err)
	}
}

// TestTelegramBareDomains: Telegram links bare domains too (t.me/x,
// evil.example/login), so every dotted hostname-like token is defanged
// unless it is the public host itself.
func TestTelegramBareDomains(t *testing.T) {
	tg := Telegram{Host: "baton.example.com"}
	tests := []struct{ body, want string }{
		{"go to t.me/x now", "go to t[.]me/x now"},
		{"evil.example/login", "evil[.]example/login"},
		{"Evil.Example", "Evil[.]Example"},
		{"x.com/evil.com", "x[.]com/evil[.]com"},
		{"see baton.example.com/x", "see baton.example.com/x"},
		{"see BATON.example.com", "see BATON.example.com"},
		{"baton.example.com.evil.com/a", "baton[.]example[.]com[.]evil[.]com/a"},
		{"evilbaton.example.com", "evilbaton[.]example[.]com"},
		{"\u0435vil.com", "\u0435vil[.]com"},
		{"evil.\u0440\u0444", "evil[.]\u0440\u0444"},
		{"mail m@example.com", "mail m@example[.]com"},
		{"host 1.2.3.4:80", "host 1[.]2[.]3[.]4:80"},
		{"evil\uff0ecom", "evil[.]com"},
		{"run T-12 cost $1.50 v1.2.3 done.", "run T-12 cost $1.50 v1.2.3 done."},
		{"open https://baton.example.com/x ok", "open https://baton.example.com/x ok"},
		{"https://evil.com/a", "[link removed]"},
	}
	for _, tc := range tests {
		if got := tg.Format("", tc.body); got != tc.want {
			t.Errorf("Format(%q) = %q, want %q", tc.body, got, tc.want)
		}
	}
	if got := (Telegram{}).Format("", "baton.example.com"); got != "baton[.]example[.]com" {
		t.Errorf("no host: %q", got)
	}
}
