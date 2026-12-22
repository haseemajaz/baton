package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/egress"
	"baton/internal/metrics"
)

func TestMetricsEndpoint(t *testing.T) {
	s, p := newServer(t)
	now := fixedNow(s, time.Now())
	h := s.Handler()

	v := getJSON(t, h, "/api/metrics")
	wantKeys(t, "metrics", v, "days denied_days denied_hosts egress_on engines from min_decided other projects totals truncated weeks")
	if v["days"] != 30.0 || len(v["projects"].([]any)) != 0 || len(v["engines"].([]any)) != 0 || len(v["denied_hosts"].([]any)) != 0 {
		t.Fatalf("empty = %v", v)
	}

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	own := func(id, item, st string) {
		exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, ended, usd)
			VALUES (?, ?, ?, 'claude', 'sonnet', 's', 'b', 'main', '', ?, ?, ?, 1)`, id, p.ID, item, st, now.Add(-time.Minute).Unix(), now.Unix())
	}
	own("r-1", "T-1", "merged")
	own("r-2", "R-4", "failed") // a routine
	exec(`INSERT INTO devices (id, name, token_hash, created) VALUES ('d1', 'laptop', 'h', 0)`)
	// The satellite's private project shows; its work project with uploads off must not, not even its name.
	for _, x := range []struct{ id, name, profile string }{{"l-1", "gamma", "private"}, {"l-2", "secretwork", "yonder"}} {
		exec(`INSERT INTO sat_state (device, kind, key, payload, updated) VALUES ('d1', 'project', ?, ?, 0)`, x.id,
			fmt.Sprintf(`{"project_id":%q,"name":%q,"profile":%q,"home":"mac","upload":false}`, x.id, x.name, x.profile))
		exec(`INSERT INTO sat_state (device, kind, key, payload, updated) VALUES ('d1', 'run', ?, ?, 0)`, "r-"+x.id,
			fmt.Sprintf(`{"project_id":%q,"project":%q,"item_id":"T-3","run_id":"r-1","tool":"codex","model":"gpt-5","state":"failed","started":%d,"ended":%d,"usd":2}`,
				x.id, x.name, now.Add(-time.Minute).Unix(), now.Unix()))
	}
	exec(`INSERT INTO events (ts, kind, text) VALUES (?, ?, ?)`, now.Unix(), egress.EventKind, egress.DeniedText("cdn.example.com"))
	s.EgressStats = func() map[string]any { return nil }

	rec := do(t, h, "GET", "/api/metrics?days=7", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "secretwork") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var m metricsJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m.Totals.Runs != 2 || m.Totals.Merged != 1 || m.Totals.Failed != 1 || m.Totals.USD != 3 || m.Other != (metrics.Other{Runs: 1, USD: 1}) {
		t.Errorf("totals = %+v other = %+v", m.Totals, m.Other)
	}
	if len(m.Projects) != 2 || m.Projects[0].Name != "alpha" || m.Projects[1].Name != "gamma (laptop)" {
		t.Errorf("projects = %+v", m.Projects)
	}
	if !m.EgressOn || len(m.DeniedHosts) != 1 || m.DeniedHosts[0].Host != "cdn.example.com" {
		t.Errorf("denied = %v %+v", m.EgressOn, m.DeniedHosts)
	}

	// The note about refused connections claims no more days than events are kept.
	s.Cfg.Retention.EventDays = 14
	if v := getJSON(t, s.Handler(), "/api/metrics?days=90"); v["denied_days"] != 14.0 {
		t.Errorf("denied_days = %v", v["denied_days"])
	}
	if v := getJSON(t, s.Handler(), "/api/metrics?days=7"); v["denied_days"] != 7.0 {
		t.Errorf("denied_days = %v", v["denied_days"])
	}
	s.Cfg.Retention.EventDays = 0 // kept for good
	if v := getJSON(t, s.Handler(), "/api/metrics?days=90"); v["denied_days"] != 90.0 {
		t.Errorf("denied_days = %v", v["denied_days"])
	}

	for _, days := range []string{"0", "8", "-7", "x", "7d"} {
		if rec := do(t, h, "GET", "/api/metrics?days="+days, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("days=%s: %d", days, rec.Code)
		}
	}
}

// The metrics sit behind the same guard and login layer as the cost report, and are read-only.
func TestMetricsAccess(t *testing.T) {
	s, _ := newServer(t)
	s.Cfg.Role = config.RoleServer
	signedIn := false
	s.Wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !signedIn {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	h := s.Handler()
	get := func(path, host string) int {
		req := httptest.NewRequest("GET", "http://"+host+path, nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, tt := range []struct {
		signedIn bool
		host     string
		want     int
	}{{false, "127.0.0.1:7420", 401}, {true, "127.0.0.1:7420", 200}, {true, "evil.example", 403}} {
		signedIn = tt.signedIn
		for _, path := range []string{"/api/cost", "/api/metrics"} {
			if got := get(path, tt.host); got != tt.want {
				t.Errorf("%s signed in %v at %s: %d, want %d", path, tt.signedIn, tt.host, got, tt.want)
			}
		}
	}
	if rec := do(t, h, "POST", "/api/metrics", "{}"); rec.Code == http.StatusOK {
		t.Errorf("POST: %d", rec.Code)
	}
}
