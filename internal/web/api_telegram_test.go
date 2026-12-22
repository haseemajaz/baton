package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"baton/internal/events"
	"baton/internal/telegram"
)

func tgDo(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:7420"+path, strings.NewReader(body))
	req.Host = "127.0.0.1:7420"
	if method != "GET" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:7420")
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// TestTelegramPanelRoutes: the card's switches and counters are for the owner's browser session only.
func TestTelegramPanelRoutes(t *testing.T) {
	s, _ := askServer(t)
	rec := tgDo(t, s, "GET", "/api/telegram", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ignored":0`) || !strings.Contains(rec.Body.String(), `"review":true`) {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body)
	}
	rec = tgDo(t, s, "PUT", "/api/telegram/notify", `{"kind":"command","on":false}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"command":false`) || telegram.KindOn(s.DB, telegram.KindCommand) {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body)
	}
	for _, body := range []string{`{"kind":"bogus","on":true}`, `{"kind":"review"}`, `nonsense`} {
		if rec := tgDo(t, s, "PUT", "/api/telegram/notify", body); rec.Code != 400 {
			t.Errorf("PUT %s = %d", body, rec.Code)
		}
	}
	// A device token or an anonymous caller (no the owner identity) reads and changes nothing.
	s.Identity = func(*http.Request) (string, bool) { return "", false }
	if rec := tgDo(t, s, "GET", "/api/telegram", ""); rec.Code != 403 {
		t.Fatalf("GET without identity = %d", rec.Code)
	}
	if rec := tgDo(t, s, "PUT", "/api/telegram/notify", `{"kind":"review","on":false}`); rec.Code != 403 || !telegram.KindOn(s.DB, telegram.KindReview) {
		t.Fatalf("PUT without identity = %d", rec.Code)
	}
}

// TestTelegramQuietRoute (T-66): the card mutes all but urgent notifications for N hours and ends the
// mute; both are audited with who did it; bad bodies and callers without the owner's identity change nothing.
func TestTelegramQuietRoute(t *testing.T) {
	s, _ := askServer(t)
	rec := tgDo(t, s, "PUT", "/api/telegram/quiet", `{"hours":2}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"quiet_until":"`) || !telegram.Quieted(s.DB, time.Now()) {
		t.Fatalf("quiet: %d %s", rec.Code, rec.Body)
	}
	if u := telegram.QuietUntil(s.DB); u.Before(time.Now().Add(110*time.Minute)) || u.After(time.Now().Add(121*time.Minute)) {
		t.Fatalf("until = %v", u)
	}
	for _, body := range []string{`{"hours":0}`, `{"hours":73}`, `{}`, `nonsense`} {
		if rec := tgDo(t, s, "PUT", "/api/telegram/quiet", body); rec.Code != 400 {
			t.Errorf("PUT %s = %d", body, rec.Code)
		}
	}
	rec = tgDo(t, s, "PUT", "/api/telegram/quiet", `{"off":true}`)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "quiet_until") || telegram.Quieted(s.DB, time.Now()) {
		t.Fatalf("off: %d %s", rec.Code, rec.Body)
	}
	evs, err := events.After(s.DB, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var muted, unmuted bool
	for _, e := range evs {
		muted = muted || strings.HasPrefix(e.Text, "notifications muted until")
		unmuted = unmuted || strings.HasPrefix(e.Text, "notifications unmuted by")
	}
	if !muted || !unmuted {
		t.Fatalf("audit: muted %v unmuted %v", muted, unmuted)
	}
	s.Identity = func(*http.Request) (string, bool) { return "", false }
	if rec := tgDo(t, s, "PUT", "/api/telegram/quiet", `{"hours":2}`); rec.Code != 403 || telegram.Quieted(s.DB, time.Now()) {
		t.Fatalf("PUT without identity = %d", rec.Code)
	}
}
