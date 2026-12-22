package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestKnowledgeMapNeedsASession: in the server role the knowledge map's endpoints answer the owner's
// browser session only: not an Access identity without a session, not a device token, not Access
// alone, and not when the request skips Access.
func TestKnowledgeMapNeedsASession(t *testing.T) {
	x := newE2E(t)
	vault := filepath.Join(x.root, "srv", "vault", "02_Projects")
	if err := os.MkdirAll(vault, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, "Alpha.md"), []byte("# Alpha\n\n## Status\nfine, see [[Beta]]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, "Beta.md"), []byte("# Beta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/brain/graph", "/api/brain/note?path=02_Projects%2FAlpha.md"} {
		code, body := x.browser("GET", path, "")
		if code != http.StatusOK || !strings.Contains(body, "Alpha") {
			t.Fatalf("browser %s = %d %s", path, code, body)
		}
		// Access identity, no Baton session.
		req, err := http.NewRequest("GET", x.edge.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Test-Email", e2eEmail)
		if code, body := x.send(req); code == http.StatusOK || strings.Contains(body, "Alpha") {
			t.Errorf("no session %s = %d %s", path, code, body)
		}
		// The satellite's device token.
		if code, body := x.device("GET", path, ""); code == http.StatusOK || strings.Contains(body, "Alpha") {
			t.Errorf("device token %s = %d %s", path, code, body)
		}
		// Straight to Baton without Access.
		rec := httptest.NewRecorder()
		x.srv.handler.ServeHTTP(rec, httptest.NewRequest("GET", "https://"+e2eHost+path, nil))
		if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "Alpha") {
			t.Errorf("no Access %s = %d %s", path, rec.Code, rec.Body)
		}
	}
}
