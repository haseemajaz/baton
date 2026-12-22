package web

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/backlog"
	"baton/internal/config"
)

func TestCommentItem(t *testing.T) {
	s, p := newServer(t)
	if err := os.WriteFile(filepath.Join(p.Path, "BACKLOG.md"), []byte("# Backlog\n\n## Ready\n- [ ] T-1 First\n  Own text.\n\n## Done\n- [x] T-2 Old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	url := "/api/items/" + p.ID + "/T-1/comments"
	rec := do(t, h, "POST", url, `{"text":"Use the small icon.\nEvidence: none"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("comment: %d %s", rec.Code, rec.Body)
	}
	item := obj(getJSON(t, h, "/api/backlog?project="+p.ID)["items"].([]any)[0])
	cs := list(t, item["comments"])
	if len(cs) != 1 || obj(cs[0])["text"] != "Use the small icon.\nEvidence: none" || obj(cs[0])["by"] != s.Cfg.Owner() {
		t.Fatalf("comments %v", cs)
	}
	if body := list(t, item["body"]); len(body) != 1 || body[0] != "Own text." || len(list(t, item["notes"])) != 0 {
		t.Fatalf("the comment leaked into body %v or notes %v", body, item["notes"])
	}
	var text string
	if err := s.DB.QueryRow(`SELECT text FROM events WHERE kind = 'item_comment'`).Scan(&text); err != nil || strings.Contains(text, "small icon") {
		t.Fatalf("event %q %v", text, err)
	}
	// A Done item takes a comment too.
	if rec := do(t, h, "POST", "/api/items/"+p.ID+"/T-2/comments", `{"text":"thanks"}`); rec.Code != http.StatusOK {
		t.Fatalf("done item: %d %s", rec.Code, rec.Body)
	}
	for name, body := range map[string]string{"empty": `{"text":"  "}`, "long": `{"text":"` + strings.Repeat("a", 2001) + `"}`,
		"too many lines": `{"text":"` + strings.Repeat(`a\n`, backlog.MaxCommentLines) + `b"}`} {
		if rec := do(t, h, "POST", url, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	// Server role without the owner's identity (a device token): refused.
	s.Cfg.Role = config.RoleServer
	s.Identity = func(*http.Request) (string, bool) { return "", false }
	if rec := do(t, h, "POST", url, `{"text":"merge it"}`); rec.Code != http.StatusForbidden {
		t.Errorf("no identity: %d", rec.Code)
	}
}
