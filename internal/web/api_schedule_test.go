package web

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/schedule"
)

func TestScheduleAPI(t *testing.T) {
	s, p := newServer(t)
	if err := os.WriteFile(filepath.Join(p.Path, "BACKLOG.md"), []byte("# Backlog\n\n## Ready\n- [ ] T-1 First @agent\n- [ ] T-2 Mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	start := "/api/items/" + p.ID + "/T-1/start-at"
	if rec := do(t, h, "POST", start, `{"when":"in 2 hours"}`); rec.Code != http.StatusOK {
		t.Fatalf("start-at: %d %s", rec.Code, rec.Body)
	}
	item := obj(getJSON(t, h, "/api/backlog?project="+p.ID)["items"].([]any)[0])
	if len(list(t, item["notes"])) != 1 || obj(list(t, item["notes"])[0])["key"] != "Start-at" {
		t.Fatalf("notes %v", item["notes"])
	}
	if rec := do(t, h, "POST", start, `{"when":""}`); rec.Code != http.StatusOK {
		t.Fatalf("clear: %d %s", rec.Code, rec.Body)
	}
	for url, body := range map[string]string{start: `{"when":"soonish"}`, "/api/items/" + p.ID + "/T-2/start-at": `{"when":"02:00"}`,
		"/api/reminders": `{"text":"x","when":"never"}`} {
		if rec := do(t, h, "POST", url, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s %s: %d", url, body, rec.Code)
		}
	}

	if rec := do(t, h, "POST", "/api/reminders", `{"text":"renew","when":"friday","project":"`+p.ID+`","item":"T-1"}`); rec.Code != http.StatusOK {
		t.Fatalf("add: %d %s", rec.Code, rec.Body)
	}
	for _, body := range []string{
		`{"text":"x","when":"friday","item":"T-1"}`,
		`{"text":"x","when":"friday","project":"` + p.ID + `","item":"T-999"}`,
		`{"text":"x","when":"friday","project":"` + p.ID + `","item":"../secrets"}`,
		`{"text":"x","when":"friday","project":"` + p.ID + `","item":"T-1111111111111111111111"}`,
	} {
		if rec := do(t, h, "POST", "/api/reminders", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, rec.Code)
		}
	}
	s.CanRemind = func() bool { return false }
	if rec := do(t, h, "POST", "/api/reminders", `{"text":"x","when":"friday"}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "nothing can deliver") {
		t.Errorf("no channel: %d %s", rec.Code, rec.Body)
	}
	s.CanRemind = nil
	(&schedule.Messenger{DB: s.DB, Send: func(string, string) error { return errors.New("post https://hooks.example.com/SECRET") }}).Deliver(time.Now().Add(8 * 24 * time.Hour))
	got := getJSON(t, h, "/api/reminders")
	if why, _ := obj(list(t, got["reminders"])[0])["failed"].(string); why == "" || strings.Contains(why, "SECRET") {
		t.Errorf("failed = %q", why)
	}
	rs := list(t, got["reminders"])
	if len(rs) != 1 || obj(rs[0])["text"] != "renew" || obj(rs[0])["item"] != "T-1" || got["time_zone"] == "" {
		t.Fatalf("reminders %v", got)
	}
	if len(list(t, got["sent"])) != 0 {
		t.Fatalf("sent %v", got["sent"])
	}
	// Once sent it is still readable: a message about a work project does not carry the text.
	(&schedule.Messenger{DB: s.DB, Send: func(string, string) error { return nil }}).Deliver(time.Now().Add(8 * 24 * time.Hour))
	after := getJSON(t, h, "/api/reminders")
	if sent := list(t, after["sent"]); len(list(t, after["reminders"])) != 0 || len(sent) != 1 || obj(sent[0])["text"] != "renew" {
		t.Fatalf("after sending %v", after)
	}
	cancel := "/api/reminders/" + strconv.Itoa(int(obj(rs[0])["id"].(float64))) + "/cancel"

	// Server role without the owner's identity (a device token): nothing may be scheduled or read.
	s.Cfg.Role = config.RoleServer
	s.Identity = func(*http.Request) (string, bool) { return "", false }
	for _, c := range [][3]string{{"POST", start, `{"when":"02:00"}`}, {"POST", "/api/reminders", `{"text":"x","when":"02:00"}`}, {"POST", cancel, `{}`}, {"GET", "/api/reminders", ""}} {
		if rec := do(t, h, c[0], c[1], c[2]); rec.Code != http.StatusForbidden {
			t.Errorf("no identity %s %s: %d", c[0], c[1], rec.Code)
		}
	}
	s.Identity = func(*http.Request) (string, bool) { return "owner@example.com", true }
	if rec := do(t, h, "POST", cancel, `{}`); rec.Code != http.StatusNotFound {
		t.Fatalf("cancel a sent one: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "POST", "/api/reminders", `{"text":"again","when":"friday"}`); rec.Code != http.StatusOK {
		t.Fatalf("add: %d %s", rec.Code, rec.Body)
	}
	cancel = "/api/reminders/" + strconv.Itoa(int(obj(list(t, getJSON(t, h, "/api/reminders")["reminders"])[0])["id"].(float64))) + "/cancel"
	if rec := do(t, h, "POST", cancel, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
}
