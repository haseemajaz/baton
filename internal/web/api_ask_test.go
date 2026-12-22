package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"baton/internal/actions"
	"baton/internal/config"
	"baton/internal/orchestrator"
)

// askServer is a server-role Server with an Ask service whose model is scripted.
func askServer(t *testing.T) (*Server, *[]string) {
	t.Helper()
	s, p := newServer(t)
	s.Cfg.Role = config.RoleServer
	s.Cfg.Server.PublicHost = "baton.example.com"
	var replies []string
	s.Ask = &orchestrator.Service{DB: s.DB, Cfg: s.Cfg, Vault: s.Vault, Actions: actions.Deps{DB: s.DB},
		Agent: func(context.Context, string, string, float64) (orchestrator.AgentResult, error) {
			r := replies[0]
			replies = replies[1:]
			return orchestrator.AgentResult{Text: r, USD: 0.01}, nil
		}}
	s.Identity = func(*http.Request) (string, bool) { return "owner@example.com", true }
	replies = append(replies, `{"reply":"Filing it.","project_id":"`+p.ID+`","tasks":[{"title":"Write more tests","size":"s","body":"cover it"}],"start":false,"confidence":0.9}`)
	return s, &replies
}

func askDo(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:7420"+path, strings.NewReader(body))
	req.Host = "127.0.0.1:7420"
	if method == "POST" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:7420")
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestAskRoutesRoundTrip(t *testing.T) {
	s, _ := askServer(t)
	rec := askDo(t, s, "GET", "/api/ask", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"messages":[]`) || !strings.Contains(rec.Body.String(), `"daily_usd":5`) {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body)
	}
	rec = askDo(t, s, "POST", "/api/ask/messages", `{"text":"alpha: write more tests"}`)
	if rec.Code != 200 {
		t.Fatalf("send: %d %s", rec.Code, rec.Body)
	}
	var sent struct {
		User, Assistant struct {
			ID    int64  `json:"id"`
			State string `json:"state"`
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sent); err != nil || sent.Assistant.State != "proposed" {
		t.Fatalf("send: %s %v", rec.Body, err)
	}
	id := "/api/ask/messages/" + itoa(sent.Assistant.ID) + "/apply"
	if rec := askDo(t, s, "POST", id, `{"action":"nonsense"}`); rec.Code != 400 {
		t.Fatalf("bad action: %d %s", rec.Code, rec.Body)
	}
	if rec := askDo(t, s, "POST", "/api/ask/messages/9999/apply", `{"action":"file"}`); rec.Code != 404 {
		t.Fatalf("unknown message: %d", rec.Code)
	}
	if rec := askDo(t, s, "POST", "/api/ask/messages/abc/apply", `{"action":"file"}`); rec.Code != 400 {
		t.Fatalf("bad id: %d", rec.Code)
	}
	if rec := askDo(t, s, "POST", id, `{"action":"file"}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"state":"filed"`) {
		t.Fatalf("apply: %d %s", rec.Code, rec.Body)
	}
	if rec := askDo(t, s, "POST", id, `{"action":"file"}`); rec.Code != 409 {
		t.Fatalf("second apply: %d %s", rec.Code, rec.Body)
	}
	if rec := askDo(t, s, "POST", "/api/ask/messages", `{"text":"   "}`); rec.Code != 400 {
		t.Fatalf("empty message: %d", rec.Code)
	}
	if rec := askDo(t, s, "POST", "/api/ask/clear", "{}"); rec.Code != 200 {
		t.Fatalf("clear: %d", rec.Code)
	}
	if rec := askDo(t, s, "GET", "/api/ask", ""); !strings.Contains(rec.Body.String(), `"messages":[]`) {
		t.Fatalf("after clear: %s", rec.Body)
	}
}

// Like the manual run, Ask is a browser route of the server role: without the owner's
// verified identity every route refuses, and outside the server role there are none.
func TestAskRoutesNeedOwnerAndTheServerRole(t *testing.T) {
	routes := []struct{ method, path, body string }{
		{"GET", "/api/ask", ""},
		{"POST", "/api/ask/messages", `{"text":"alpha: x"}`},
		{"POST", "/api/ask/messages/1/apply", `{"action":"file"}`},
		{"POST", "/api/ask/clear", "{}"},
	}
	t.Run("no identity", func(t *testing.T) {
		s, _ := askServer(t)
		s.Identity = func(*http.Request) (string, bool) { return "", false }
		for _, r := range routes {
			if rec := askDo(t, s, r.method, r.path, r.body); rec.Code != http.StatusForbidden {
				t.Errorf("%s %s: %d, want 403", r.method, r.path, rec.Code)
			}
		}
		s.Identity = nil
		for _, r := range routes {
			if rec := askDo(t, s, r.method, r.path, r.body); rec.Code != http.StatusForbidden {
				t.Errorf("%s %s without an Identity hook: %d, want 403", r.method, r.path, rec.Code)
			}
		}
	})
	t.Run("local role", func(t *testing.T) {
		s, _ := askServer(t)
		s.Cfg.Role = config.RoleLocal
		for _, r := range routes {
			if rec := askDo(t, s, r.method, r.path, r.body); rec.Code != http.StatusNotFound {
				t.Errorf("%s %s in the local role: %d, want 404", r.method, r.path, rec.Code)
			}
		}
	})
	t.Run("no service", func(t *testing.T) {
		s, _ := askServer(t)
		s.Ask = nil
		for _, r := range routes {
			if rec := askDo(t, s, r.method, r.path, r.body); rec.Code != http.StatusNotFound {
				t.Errorf("%s %s without Ask: %d, want 404", r.method, r.path, rec.Code)
			}
		}
	})
	t.Run("cross-origin write", func(t *testing.T) {
		s, _ := askServer(t)
		req := httptest.NewRequest("POST", "http://127.0.0.1:7420/api/ask/messages", strings.NewReader(`{"text":"alpha: x"}`))
		req.Host = "127.0.0.1:7420"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://evil.example.org")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("cross-origin: %d", rec.Code)
		}
	})
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
