package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/connectors"
	"baton/internal/credentials"
	"baton/internal/engines"
	"baton/internal/routing"
)

type presentCreds struct{ has, logins map[string]bool }

func (p presentCreds) Has(n string) bool   { return p.has[n] }
func (p presentCreds) Login(n string) bool { return p.logins[n] }

func enginesServer(t *testing.T, role string) (*Server, *EnginesAPI, *int) {
	t.Helper()
	s, _ := newServer(t)
	s.Cfg.Role = role
	probes := 0
	creds := credentials.NewMemory()
	api := &EnginesAPI{DB: s.DB, Cfg: s.Cfg, OwnLogin: role != config.RoleServer,
		Creds:    presentCreds{has: map[string]bool{"openrouter-api-key": true}, logins: map[string]bool{"google-login": true}},
		Registry: &connectors.Registry{DB: s.DB, Creds: creds, Home: t.TempDir()},
		Now:      func() time.Time { return time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC) },
		Probe: func(_ context.Context, in engines.Info, bin string) engines.Probe {
			probes++
			if in.ID == engines.Antigravity {
				return engines.Probe{Error: bin + " not found"}
			}
			return engines.Probe{Installed: true, Path: "/usr/local/bin/" + bin, Version: "1.2.3"}
		}}
	s.Routes = append(s.Routes, api.Routes)
	return s, api, &probes
}

func sendE(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:7420"+path, strings.NewReader(body))
	req.Host = "127.0.0.1:7420"
	if method != "GET" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

type enginesView struct {
	Role     string `json:"role"`
	Editable bool   `json:"editable"`
	Engines  []struct {
		ID          string `json:"id"`
		Enabled     bool   `json:"enabled"`
		Ready       bool   `json:"ready"`
		ReadyDetail string `json:"ready_detail"`
		Probe       engines.Probe
		Credentials []struct {
			Connector string `json:"connector"`
			Login     bool   `json:"login"`
		} `json:"credentials"`
		LastTest *struct {
			OK     bool   `json:"ok"`
			Detail string `json:"detail"`
		} `json:"last_test"`
		spendView
	} `json:"engines"`
	Profiles []struct {
		ID    string `json:"id"`
		Ready bool   `json:"ready"`
		spendView
	} `json:"profiles"`
	Routing       routing.Table `json:"routing"`
	RoutingSource string        `json:"routing_source"`
}

type spendView struct {
	Metered     bool    `json:"metered"`
	KeyLimitUSD float64 `json:"key_limit_usd"`
	SpendOK     bool    `json:"spend_ok"`
	SpendDetail string  `json:"spend_detail"`
}

func decodeView(t *testing.T, rec *httptest.ResponseRecorder) enginesView {
	t.Helper()
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var v enginesView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func auditTexts(t *testing.T, s *Server) []string {
	t.Helper()
	rows, err := s.DB.Query(`SELECT text FROM events WHERE kind = 'settings' ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var x string
		_ = rows.Scan(&x)
		out = append(out, x)
	}
	return out
}

func TestEnginesView(t *testing.T) {
	s, _, probes := enginesServer(t, config.RoleLocal)
	h := s.Handler()
	v := decodeView(t, sendE(t, h, "GET", "/api/engines", ""))
	if v.Role != config.RoleLocal || !v.Editable || v.RoutingSource != routing.SourceDefault || len(v.Engines) != len(engines.All()) {
		t.Fatalf("view %+v", v)
	}
	by := map[string]int{}
	for i, e := range v.Engines {
		by[e.ID] = i
	}
	claude, gemini, agy, oc := v.Engines[by["claude"]], v.Engines[by["gemini"]], v.Engines[by["antigravity"]], v.Engines[by["opencode"]]
	if !claude.Enabled || !claude.Ready || gemini.Enabled {
		t.Errorf("claude %+v gemini %+v", claude, gemini)
	}
	if !gemini.Ready { // Google login present
		t.Errorf("gemini %+v", gemini)
	}
	if agy.Ready || !strings.Contains(agy.ReadyDetail, "not found") {
		t.Errorf("antigravity %+v", agy)
	}
	if !oc.Ready { // the openrouter key is enough
		t.Errorf("opencode %+v", oc)
	}
	if len(gemini.Credentials) != 2 || gemini.Credentials[1].Connector != "google-login" || !gemini.Credentials[1].Login {
		t.Errorf("gemini credentials %+v", gemini.Credentials)
	}
	for _, p := range v.Profiles {
		if p.Ready != (p.ID == engines.ProfileOpenRouter) {
			t.Errorf("profile %+v", p)
		}
	}
	n := *probes
	decodeView(t, sendE(t, h, "GET", "/api/engines", ""))
	if *probes != n {
		t.Error("GET probed again within the cache time")
	}
}

func TestEnginesRoutingWritesAreAudited(t *testing.T) {
	s, _, _ := enginesServer(t, config.RoleLocal)
	h := s.Handler()
	v := decodeView(t, sendE(t, h, "GET", "/api/engines", ""))
	tab := v.Routing
	impl := tab.Routes["m"][routing.RoleImplementer]
	impl.Fallbacks = []routing.Target{{Engine: engines.Claude, Profile: engines.ProfileOpenRouter, Model: "anthropic/claude-sonnet-5"}}
	tab.Routes["m"][routing.RoleImplementer] = impl
	body, _ := json.Marshal(tab)
	v = decodeView(t, sendE(t, h, "PUT", "/api/engines/routing", string(body)))
	if v.RoutingSource != routing.SourceStored || len(v.Routing.Routes["m"][routing.RoleImplementer].Fallbacks) != 1 {
		t.Fatalf("after save %+v", v.Routing.Routes["m"])
	}
	// Invalid tables are refused with the reason and change nothing.
	bad := strings.Replace(string(body), `"profile":"openrouter"`, `"profile":"azure"`, 1)
	if rec := sendE(t, h, "PUT", "/api/engines/routing", bad); rec.Code != 400 || !strings.Contains(rec.Body.String(), "does not run on") {
		t.Fatalf("invalid: %d %s", rec.Code, rec.Body)
	}
	if rec := sendE(t, h, "PUT", "/api/engines/routing", `{"routes":`); rec.Code != 400 {
		t.Fatalf("malformed: %d", rec.Code)
	}
	v = decodeView(t, sendE(t, h, "POST", "/api/engines/gemini/enabled", `{"enabled":true}`))
	for _, e := range v.Engines {
		if e.ID == "gemini" && !e.Enabled {
			t.Fatal("gemini not enabled")
		}
	}
	if rec := sendE(t, h, "POST", "/api/engines/gemini/enabled", `{}`); rec.Code != 400 {
		t.Fatalf("missing enabled: %d", rec.Code)
	}
	if rec := sendE(t, h, "POST", "/api/engines/gpt/enabled", `{"enabled":true}`); rec.Code != 404 {
		t.Fatalf("unknown engine: %d", rec.Code)
	}
	v = decodeView(t, sendE(t, h, "DELETE", "/api/engines/routing", `{}`))
	if v.RoutingSource != routing.SourceDefault {
		t.Fatal("reset kept the stored table")
	}
	got := auditTexts(t, s)
	if len(got) != 3 || !strings.Contains(got[0], "engine routing changed by local: m/implementer:") ||
		!strings.Contains(got[1], "engine gemini enabled by local") || !strings.Contains(got[2], "reset to defaults by local") {
		t.Fatalf("audit %q", got)
	}
}

func TestEnginesServerRoleNeedsIdentity(t *testing.T) {
	s, api, _ := enginesServer(t, config.RoleServer)
	h := s.Handler()
	v := decodeView(t, sendE(t, h, "GET", "/api/engines", ""))
	if v.Editable {
		t.Fatal("server role without Who is editable")
	}
	for _, c := range []struct{ method, path, body string }{
		{"PUT", "/api/engines/routing", `{}`}, {"DELETE", "/api/engines/routing", `{}`},
		{"POST", "/api/engines/gemini/enabled", `{"enabled":true}`}, {"POST", "/api/engines/gemini/test", `{}`},
	} {
		if rec := sendE(t, h, c.method, c.path, c.body); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s: %d", c.method, c.path, rec.Code)
		}
	}
	api.Who = func(*http.Request) (string, bool) { return "owner@example.com", true }
	decodeView(t, sendE(t, h, "POST", "/api/engines/gemini/enabled", `{"enabled":true}`))
	if got := auditTexts(t, s); len(got) != 1 || !strings.Contains(got[0], "by owner@example.com") {
		t.Fatalf("audit %q", got)
	}
	// A write from another site is refused before the handler.
	req := httptest.NewRequest("POST", "http://127.0.0.1:7420/api/engines/gemini/enabled", strings.NewReader(`{"enabled":false}`))
	req.Host = "127.0.0.1:7420"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site write: %d", rec.Code)
	}
}

func TestEnginesTest(t *testing.T) {
	s, _, probes := enginesServer(t, config.RoleLocal)
	h := s.Handler()
	decodeView(t, sendE(t, h, "GET", "/api/engines", ""))
	n := *probes
	rec := sendE(t, h, "POST", "/api/engines/opencode/test", `{}`)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var res struct {
		OK     bool   `json:"ok"`
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if !res.OK || !strings.Contains(res.Detail, "1.2.3") || *probes != n+1 {
		t.Fatalf("test %+v probes %d", res, *probes)
	}
	rec = sendE(t, h, "POST", "/api/engines/antigravity/test", `{}`)
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res.OK || !strings.Contains(res.Detail, "not found") {
		t.Fatalf("agy test %+v", res)
	}
	v := decodeView(t, sendE(t, h, "GET", "/api/engines", ""))
	for _, e := range v.Engines {
		switch e.ID {
		case "opencode":
			if e.LastTest == nil || !e.LastTest.OK {
				t.Errorf("opencode last test %+v", e.LastTest)
			}
		case "antigravity":
			if e.LastTest == nil || e.LastTest.OK {
				t.Errorf("antigravity last test %+v", e.LastTest)
			}
		case "claude":
			if e.LastTest != nil {
				t.Error("untested engine has a last test")
			}
		}
	}
	if rec := sendE(t, h, "POST", "/api/engines/nope/test", `{}`); rec.Code != 404 {
		t.Fatalf("unknown: %d", rec.Code)
	}
}

// TestEnginesKeyLimit: Gemini (no streamed usage) is not spend-bounded
// until a key limit is recorded; the change is audited and survives a
// routing save that does not carry key limits.
func TestEnginesKeyLimit(t *testing.T) {
	s, _, _ := enginesServer(t, config.RoleLocal)
	h := s.Handler()
	find := func(v enginesView, id string) spendView {
		for _, e := range v.Engines {
			if e.ID == id {
				return e.spendView
			}
		}
		for _, p := range v.Profiles {
			if p.ID == id {
				return p.spendView
			}
		}
		t.Fatalf("no %s", id)
		return spendView{}
	}
	v := decodeView(t, sendE(t, h, "GET", "/api/engines", ""))
	if g := find(v, "gemini"); g.Metered || g.SpendOK || !strings.Contains(g.SpendDetail, "set a spend limit on its key") {
		t.Fatalf("gemini %+v", g)
	}
	if o := find(v, "opencode"); !o.Metered || !o.SpendOK {
		t.Fatalf("opencode %+v", o)
	}
	if d := find(v, engines.ProfileDeepSeek); !d.Metered {
		t.Fatalf("deepseek %+v", d)
	}
	v = decodeView(t, sendE(t, h, "POST", "/api/engines/gemini/key-limit", `{"usd":25}`))
	if g := find(v, "gemini"); !g.SpendOK || g.KeyLimitUSD != 25 || !strings.Contains(g.SpendDetail, "key limit set at provider: $25") {
		t.Fatalf("gemini %+v", g)
	}
	for _, tc := range []struct{ path, body string }{
		{"/api/engines/gemini/key-limit", `{"usd":-1}`},
		{"/api/engines/gemini/key-limit", `{}`},
	} {
		if rec := sendE(t, h, "POST", tc.path, tc.body); rec.Code != 400 {
			t.Errorf("%s %s: %d", tc.path, tc.body, rec.Code)
		}
	}
	for _, id := range []string{"claude", "gpt"} {
		if rec := sendE(t, h, "POST", "/api/engines/"+id+"/key-limit", `{"usd":5}`); rec.Code != 404 {
			t.Errorf("%s: %d", id, rec.Code)
		}
	}
	body, _ := json.Marshal(map[string]any{"enabled": v.Routing.Enabled, "routes": v.Routing.Routes})
	v = decodeView(t, sendE(t, h, "PUT", "/api/engines/routing", string(body)))
	if find(v, "gemini").KeyLimitUSD != 25 {
		t.Fatal("a routing save without key limits dropped them")
	}
	v = decodeView(t, sendE(t, h, "POST", "/api/engines/gemini/key-limit", `{"usd":0}`))
	if find(v, "gemini").KeyLimitUSD != 0 {
		t.Fatal("not removed")
	}
	got := auditTexts(t, s)
	if len(got) < 2 || !strings.Contains(got[0], "key limit changed by local: gemini key limit at provider $0 -> $25") ||
		!strings.Contains(got[len(got)-1], "$25 -> $0") {
		t.Fatalf("audit %q", got)
	}
}

// nullPaths lists every JSON null in v by path.
func nullPaths(path string, v any) []string {
	var out []string
	switch x := v.(type) {
	case nil:
		out = append(out, path)
	case map[string]any:
		for k, c := range x {
			out = append(out, nullPaths(path+"."+k, c)...)
		}
	case []any:
		for i, c := range x {
			out = append(out, nullPaths(path+"["+strconv.Itoa(i)+"]", c)...)
		}
	}
	return out
}

// The Models view iterates every list in the view: a null there blanks the
// page (T-24). The nullable scalars the UI types as `x | null` are allowed:
// last_test (an engine never tested) and a credential's checked_at.
func TestEnginesViewHasNoNullLists(t *testing.T) {
	for _, stored := range []bool{false, true} {
		s, _, _ := enginesServer(t, config.RoleLocal)
		h := s.Handler()
		if stored {
			// A stored table that leaves maps and fallbacks out.
			put := `{"routes":{"s":{"implementer":{"engine":"claude","model":"claude-haiku-5-5"}}}}`
			if rec := sendE(t, h, "PUT", "/api/engines/routing", put); rec.Code != 200 {
				t.Fatalf("put: %d %s", rec.Code, rec.Body)
			}
		}
		rec := sendE(t, h, "GET", "/api/engines", "")
		var v map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		if n := len(v["engines"].([]any)); n != len(engines.All()) {
			t.Fatalf("%d engines", n)
		}
		if n := len(v["profiles"].([]any)); n != len(engines.Profiles()) {
			t.Fatalf("%d profiles", n)
		}
		for _, p := range nullPaths("view", v) {
			if !strings.HasSuffix(p, ".last_test") && !strings.HasSuffix(p, ".checked_at") {
				t.Errorf("stored=%v: null at %s", stored, p)
			}
		}
	}
}
