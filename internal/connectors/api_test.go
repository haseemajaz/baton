package connectors

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func apiDo(t *testing.T, mux *http.ServeMux, method, path, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestConnectorsAPI(t *testing.T) {
	r, h, _, creds := newReg(t)
	mux := http.NewServeMux()
	r.Routes(mux)

	// GET: contract of Task 8.
	code, body := apiDo(t, mux, "GET", "/api/connectors", "")
	if code != 200 {
		t.Fatalf("GET = %d %s", code, body)
	}
	var list struct {
		Connectors []map[string]any `json:"connectors"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil || len(list.Connectors) != len(Kinds) {
		t.Fatalf("list = %v, %v", list, err)
	}
	first := list.Connectors[0]
	for _, k := range []string{"name", "kind", "config", "secret_set", "status", "checked_at", "detail", "set_command"} {
		if _, ok := first[k]; !ok {
			t.Errorf("missing field %q in %v", k, first)
		}
	}
	if first["checked_at"] != nil || first["status"] != "unset" {
		t.Errorf("fresh connector = %v", first)
	}
	if m, ok := first["config"].(map[string]any); !ok || m == nil {
		t.Errorf("config must be an object: %v", first["config"])
	}

	// POST config: 200 and the merged status.
	code, body = apiDo(t, mux, "POST", "/api/connectors/forgejo", `{"url":"https://git.example.com","owner":"baton"}`)
	var st Status
	if code != 200 || json.Unmarshal([]byte(body), &st) != nil || st.Config["url"] != "https://git.example.com" {
		t.Fatalf("POST config = %d %s", code, body)
	}

	// Secret-like keys: 400, case-insensitive, nothing stored, value never echoed.
	for _, b := range []string{
		`{"token":"` + secretVal + `"}`, `{"Token":"` + secretVal + `"}`, `{"api_key":"` + secretVal + `"}`,
		`{"SECRET":"x"}`, `{"password":"x"}`, `{"url":"https://x.example.com","client_secret":"x"}`,
		`{"ssh_host_key":"x"}`,
	} {
		code, body = apiDo(t, mux, "POST", "/api/connectors/forgejo", b)
		if code != 400 || strings.Contains(body, secretVal) {
			t.Errorf("body %s -> %d %s", b, code, body)
		}
	}
	if s, _ := r.Get("forgejo"); s.Config["url"] != "https://git.example.com" {
		t.Errorf("a rejected body changed the config: %v", s.Config)
	}
	noSecret(t, "table", dumpConnectorsTable(t, r.DB))

	// Other bad requests.
	for _, tc := range []struct {
		path, body string
		want       int
	}{
		{"/api/connectors/forgejo", `not json`, 400},
		{"/api/connectors/forgejo", `null`, 400},
		{"/api/connectors/forgejo", `[]`, 400},
		{"/api/connectors/forgejo", `{"url":5}`, 400},
		{"/api/connectors/forgejo", `{"colour":"red"}`, 400},
		{"/api/connectors/nope", `{}`, 404},
		{"/api/connectors/nope/test", ``, 404},
	} {
		if code, body := apiDo(t, mux, "POST", tc.path, tc.body); code != tc.want {
			t.Errorf("POST %s %s = %d %s, want %d", tc.path, tc.body, code, body, tc.want)
		}
	}
	if code, _ := apiDo(t, mux, "GET", "/api/connectors/forgejo", ""); code != 405 {
		t.Errorf("GET {name} = %d, want 405", code)
	}
	if code, _ := apiDo(t, mux, "POST", "/api/connectors", ""); code != 405 {
		t.Errorf("POST list = %d, want 405", code)
	}

	// Test route.
	_ = creds.Set("forgejo-token", secretVal)
	h.routes["git.example.com/api/v1/user"] = fakeResp{200, `{"login":"owner"}`, nil}
	code, body = apiDo(t, mux, "POST", "/api/connectors/forgejo/test", "")
	if code != 200 || json.Unmarshal([]byte(body), &st) != nil || st.Status != "ok" || st.CheckedAt == nil || !st.SecretSet {
		t.Fatalf("test = %d %s", code, body)
	}
	noSecret(t, "test response", body)

	// A failing test is still a 200 with status failing.
	h.routes["git.example.com/api/v1/user"] = fakeResp{500, `{}`, nil}
	code, body = apiDo(t, mux, "POST", "/api/connectors/forgejo/test", "")
	if code != 200 || !strings.Contains(body, `"status":"failing"`) {
		t.Errorf("failing test = %d %s", code, body)
	}

	// List now shows the stored state.
	_, body = apiDo(t, mux, "GET", "/api/connectors", "")
	if !strings.Contains(body, `"status":"failing"`) || strings.Contains(body, secretVal) {
		t.Errorf("list after test: %s", body)
	}
}

// TestAPIRefusesPinnedForgejoURL: with server.forgejo_url in config.toml the
// web cannot point the Forgejo token at another URL.
func TestAPIRefusesPinnedForgejoURL(t *testing.T) {
	r, _, _, _ := newReg(t)
	r.Defaults = map[string]map[string]string{"forgejo": {"url": "https://git.example.com"}}
	mux := http.NewServeMux()
	r.Routes(mux)
	code, body := apiDo(t, mux, "POST", "/api/connectors/forgejo", `{"url":"https://evil.example.com"}`)
	if code != http.StatusBadRequest || !strings.Contains(body, "server.forgejo_url") {
		t.Fatalf("POST pinned url = %d %s, want 400", code, body)
	}
	if s, _ := r.Get("forgejo"); s.Config["url"] != "https://git.example.com" {
		t.Fatalf("url = %q", s.Config["url"])
	}
}
