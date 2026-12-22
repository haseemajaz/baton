package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"baton/internal/breaker"
	"baton/internal/dispatch"
	"baton/internal/settings"
)

// T-56: the dispatcher status carries the drain, the breaker (trip and skipped projects) and the
// egress counters; the owner's identity resets the breaker; a Run while draining says so.
func TestDispatchStatusBreakerDrainAndReset(t *testing.T) {
	s, p := newServer(t)
	fixedNow(s, time.Now())
	d, _ := withDispatcher(t, s)
	s.EgressStats = func() map[string]any {
		return map[string]any{"enabled": true, "denied": 3, "allowed": 9, "top_denied": []string{"evil.example x3"}}
	}
	h := s.Handler()
	var st struct {
		Draining bool `json:"draining"`
		Breaker  struct {
			Tripped bool   `json:"tripped"`
			Reason  string `json:"reason"`
			Skipped []struct {
				ProjectID string `json:"project_id"`
				Text      string `json:"text"`
			} `json:"skipped"`
		} `json:"breaker"`
		Egress map[string]any `json:"egress"`
	}
	get := func() {
		rec := do(t, h, "GET", "/api/dispatch", "")
		if rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		st.Breaker.Skipped = nil
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
	}
	get()
	if st.Draining || st.Breaker.Tripped || len(st.Breaker.Skipped) != 0 || st.Egress["denied"] != float64(3) {
		t.Fatalf("idle status = %+v", st)
	}

	// three failures in a project skip it; three infra failures trip the global breaker
	br := d.BreakerService()
	for i := 0; i < 3; i++ {
		br.RecordFailure(p.ID, "gate failed", breaker.KindTask)
	}
	for i := 0; i < 3; i++ {
		br.RecordFailure("", "anthropic 529", breaker.KindInfra)
	}
	if err := settings.Set(s.DB, settings.KeyDrain, "true"); err != nil {
		t.Fatal(err)
	}
	get()
	if !st.Draining || !st.Breaker.Tripped || !strings.Contains(st.Breaker.Reason, "529") || len(st.Breaker.Skipped) != 1 ||
		st.Breaker.Skipped[0].ProjectID != p.ID || !strings.Contains(st.Breaker.Skipped[0].Text, "3 failures in a row") {
		t.Fatalf("status = %+v", st)
	}
	// the Projects view says why the project is skipped
	var list struct {
		Projects []struct {
			ID      string `json:"id"`
			Breaker string `json:"breaker"`
		} `json:"projects"`
	}
	if rec := do(t, h, "GET", "/api/projects", ""); rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &list) != nil {
		t.Fatalf("projects: %d", rec.Code)
	}
	found := false
	for _, r := range list.Projects {
		if r.ID == p.ID {
			found = strings.Contains(r.Breaker, "3 failures in a row")
		}
	}
	if !found {
		t.Fatalf("the Projects view lacks the skip reason: %+v", list)
	}
	// a Run says the deploy is draining
	if rec := do(t, h, "POST", "/api/runs/"+p.ID+"/T-1", ``); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "draining") {
		t.Fatalf("run while draining: %d %s", rec.Code, rec.Body)
	}
	// reset (local role: "local" identity) clears both
	if rec := do(t, h, "POST", "/api/dispatch/breaker/reset", ``); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"reset":true`) {
		t.Fatalf("reset: %d %s", rec.Code, rec.Body)
	}
	get()
	if st.Breaker.Tripped || len(st.Breaker.Skipped) != 0 {
		t.Fatalf("after reset: %+v", st)
	}
	_ = dispatch.ReasonBreaker
}

// The breaker reset is the owner's identity only (server role).
func TestBreakerResetNeedsOwnersIdentity(t *testing.T) {
	e := newHoldEnv(t)
	withDispatcher(t, e.s)
	e.identity = false
	if rec := do(t, e.h, "POST", "/api/dispatch/breaker/reset", ``); rec.Code != http.StatusForbidden {
		t.Fatalf("reset without identity: %d", rec.Code)
	}
	e.identity = true
	if rec := do(t, e.h, "POST", "/api/dispatch/breaker/reset", ``); rec.Code != 200 {
		t.Fatalf("reset: %d %s", rec.Code, rec.Body)
	}
}

// Allowing the web tools needs a passkey session and is audited; turning them off needs identity only.
func TestProjectAgentWebNeedsPasskeyToAllow(t *testing.T) {
	e := newHoldEnv(t)
	url := "/api/projects/" + e.a + "/agent-web"
	e.passkey = false
	if rec := do(t, e.h, "POST", url, `{"allowed":true}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "passkey") {
		t.Fatalf("allow without passkey: %d %s", rec.Code, rec.Body)
	}
	if dispatch.AgentWebAllowed(e.s.DB, e.a) {
		t.Fatal("allowed without a passkey")
	}
	e.passkey = true
	if rec := do(t, e.h, "POST", url, `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty body: %d", rec.Code)
	}
	if rec := do(t, e.h, "POST", "/api/projects/"+e.local+"/agent-web", `{"allowed":true}`); rec.Code != http.StatusConflict {
		t.Fatalf("a project not homed on the server: %d", rec.Code)
	}
	if rec := do(t, e.h, "POST", url, `{"allowed":true}`); rec.Code != 200 || !dispatch.AgentWebAllowed(e.s.DB, e.a) {
		t.Fatalf("allow: %d %s", rec.Code, rec.Body)
	}
	if got := strings.Join(e.eventsOf(t, "agent_web"), "\n"); !strings.Contains(got, "refused") || !strings.Contains(got, "web tools (WebFetch, WebSearch) allowed") {
		t.Fatalf("audit: %v", got)
	}
	var list struct {
		Projects []struct {
			ID       string `json:"id"`
			AgentWeb *bool  `json:"agent_web"`
		} `json:"projects"`
	}
	if rec := do(t, e.h, "GET", "/api/projects", ""); rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &list) != nil {
		t.Fatal("projects")
	}
	for _, r := range list.Projects {
		if r.ID == e.a && (r.AgentWeb == nil || !*r.AgentWeb) {
			t.Fatalf("Projects view: %+v", r)
		}
		if r.ID == e.local && r.AgentWeb != nil {
			t.Fatalf("a project not on the server shows the switch: %+v", r)
		}
	}
	// off: identity only
	e.passkey = false
	if rec := do(t, e.h, "POST", url, `{"allowed":false}`); rec.Code != 200 || dispatch.AgentWebAllowed(e.s.DB, e.a) {
		t.Fatalf("turn off: %d", rec.Code)
	}
	e.identity = false
	if rec := do(t, e.h, "POST", url, `{"allowed":false}`); rec.Code != http.StatusForbidden {
		t.Fatalf("off without identity: %d", rec.Code)
	}
}

// The spending view and PUT carry the monthly default, the per-project default and the overrides.
func TestSpendingProjectCaps(t *testing.T) {
	s, p := newServer(t)
	fixedNow(s, time.Now())
	h := s.Handler()
	rec := do(t, h, "GET", "/api/settings/spending", "")
	var v struct {
		Effective limitsJSON       `json:"effective"`
		Projects  []map[string]any `json:"projects"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &v) != nil {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if v.Effective.MonthlyUSD != 300 || *v.Effective.ProjectDailyUSD != 20 || len(v.Projects) == 0 {
		t.Fatalf("effective = %+v projects %v", v.Effective, v.Projects)
	}
	body := `{"daily_usd":50,"cap_usd":{"s":3,"m":6,"l":12},"codex_runs_per_day":6,"monthly_usd":250,"project_daily_usd":15,"project_usd":{"` + p.ID + `":40}}`
	if rec := rdo(t, s, "PUT", "/api/settings/spending", body); rec.Code != 200 {
		t.Fatalf("put: %d %s", rec.Code, rec.Body)
	} else if json.Unmarshal(rec.Body.Bytes(), &v) != nil || *v.Effective.ProjectDailyUSD != 15 || v.Effective.ProjectUSD[p.ID] != 40 || v.Effective.MonthlyUSD != 250 {
		t.Fatalf("after put: %+v", v.Effective)
	}
	if rec := rdo(t, s, "PUT", "/api/settings/spending", strings.Replace(body, `"project_daily_usd":15`, `"project_daily_usd":-1`, 1)); rec.Code != http.StatusBadRequest {
		t.Fatalf("a negative project cap: %d", rec.Code)
	}
}
