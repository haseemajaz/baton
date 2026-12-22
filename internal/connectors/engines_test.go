package connectors

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEngineKeyConnectors(t *testing.T) {
	tests := []struct {
		name, kind, route, body string
		code                    int
		header, want            string
		status, detail          string
	}{
		{name: "gemini ok", kind: "gemini", route: "generativelanguage.googleapis.com/v1beta/models", code: 200,
			body: `{"models":[{"name":"models/gemini-3.8-flash"}]}`, header: "X-Goog-Api-Key", want: secretVal, status: StatusOK, detail: "nothing generated"},
		{name: "gemini bad key", kind: "gemini", route: "generativelanguage.googleapis.com/v1beta/models", code: 400, body: `{}`,
			status: StatusFailing, detail: "HTTP 400"},
		{name: "deepseek ok", kind: "deepseek", route: "api.deepseek.com/models", code: 200,
			body: `{"object":"list","data":[{"id":"deepseek-flash"},{"id":"deepseek-v4-pro"}]}`, header: "Authorization", want: "Bearer " + secretVal,
			status: StatusOK, detail: "deepseek-v4-pro"},
		{name: "openrouter ok", kind: "openrouter", route: "openrouter.ai/api/v1/key", code: 200,
			body: `{"data":{"label":"baton","usage":1.5,"limit":20,"limit_remaining":18.5,"is_free_tier":false}}`, header: "Authorization",
			want: "Bearer " + secretVal, status: StatusOK, detail: "$18.50 of its limit left"},
		{name: "openrouter 401", kind: "openrouter", route: "openrouter.ai/api/v1/key", code: 401, body: `{"error":"` + secretVal + `"}`,
			status: StatusFailing, detail: "HTTP 401"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, h, _, creds := newReg(t)
			if s := r.Test(context.Background(), tt.kind); s.Status != StatusUnset || !strings.Contains(s.Detail, "baton connector set "+tt.kind) {
				t.Fatalf("without key: %+v", s)
			}
			sec, err := SecretFor(tt.kind)
			if err != nil {
				t.Fatal(err)
			}
			_ = creds.Set(sec, secretVal)
			h.routes[tt.route] = fakeResp{code: tt.code, body: tt.body}
			s := r.Test(context.Background(), tt.kind)
			if s.Status != tt.status || !strings.Contains(s.Detail, tt.detail) || strings.Contains(s.Detail, secretVal) {
				t.Fatalf("%+v", s)
			}
			if tt.header != "" && h.reqs[len(h.reqs)-1].Header.Get(tt.header) != tt.want {
				t.Fatalf("header %s = %q", tt.header, h.reqs[len(h.reqs)-1].Header.Get(tt.header))
			}
			if strings.Contains(h.reqs[len(h.reqs)-1].URL.String(), secretVal) {
				t.Fatal("secret in the URL")
			}
		})
	}
}

func TestEngineLoginConnectors(t *testing.T) {
	r, _, _, _ := newReg(t)
	if s := r.Test(context.Background(), "google-login"); s.Status != StatusUnset || !strings.Contains(s.Detail, "not logged in") {
		t.Fatalf("%+v", s)
	}
	p := filepath.Join(r.Home, ".gemini", "oauth_creds.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(`{"refresh_token":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if s := r.Test(context.Background(), "google-login"); s.Status != StatusOK {
		t.Fatalf("%+v", s)
	}
	// Server role: the engines' own logins are never used by runs.
	r.NoOwnLogins = true
	if s := r.Test(context.Background(), "google-login"); s.Status != StatusUnset || !strings.Contains(s.Detail, "Mac only") {
		t.Fatalf("server role: %+v", s)
	}
	// Antigravity's keyring login is never usable on the VM.
	if s := r.Test(context.Background(), "antigravity"); s.Status != StatusUnset || !strings.Contains(s.Detail, "agy login") {
		t.Fatalf("%+v", s)
	}
	if _, err := SecretFor("google-login"); err == nil || !strings.Contains(err.Error(), "keeps no secret") {
		t.Fatalf("SecretFor: %v", err)
	}
}
