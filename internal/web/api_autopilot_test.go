package web

import (
	"baton/internal/review"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/autopilot"
	"baton/internal/orchestrator"
	"baton/internal/projects"
	"baton/internal/routines"
	"baton/internal/satellite"
	"baton/internal/settings"
	"baton/internal/telegram"
)

// autopilotEnv is the hold environment plus a routines service and a Yonder project homed on the server.
type autopilotEnv struct {
	*holdEnv
	yonder string
	// fresh: the session has a passkey assertion from the last five minutes (step-up)
	fresh bool
}

func newAutopilotEnv(t *testing.T) *autopilotEnv {
	t.Helper()
	e := &autopilotEnv{holdEnv: newHoldEnv(t), fresh: true}
	e.s.PasskeyFresh = func(*http.Request) bool { return e.fresh }
	e.s.Routines = &routines.Service{DB: e.s.DB, Cfg: e.s.Cfg, Actions: actions.Deps{DB: e.s.DB},
		Now: func() time.Time { return time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC) }}
	e.h = e.s.Handler()
	// newServer's alpha is a Yonder project; home it on the server like the others
	e.yonder = e.local
	setHomeRow(t, e.s, e.yonder, satellite.HomeServer, false)
	return e
}

func (e *autopilotEnv) call(t *testing.T, method, path, body string, want int) []byte {
	t.Helper()
	rec := rdo(t, e.s, method, path, body)
	if rec.Code != want {
		t.Fatalf("%s %s: %d %s (want %d)", method, path, rec.Code, rec.Body, want)
	}
	return rec.Body.Bytes()
}

type apState struct {
	Autostart bool `json:"autostart"`
	Projects  []struct {
		ID          string   `json:"id"`
		AgentsHeld  bool     `json:"agents_held"`
		Covered     bool     `json:"covered"`
		AutoMerge   bool     `json:"auto_merge"`
		PlanRoutine bool     `json:"plan_routine"`
		DenyGlobs   []string `json:"deny_globs"`
		MaxLines    int      `json:"max_diff_lines"`
		MaxFiles    int      `json:"max_files"`
		DailyCap    int      `json:"daily_cap"`
	} `json:"projects"`
}

func (e *autopilotEnv) state(t *testing.T) apState {
	t.Helper()
	var st apState
	if err := json.Unmarshal(e.call(t, "GET", "/api/autopilot", "", 200), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func (st apState) of(id string) (i int, ok bool) {
	for i, p := range st.Projects {
		if p.ID == id {
			return i, true
		}
	}
	return 0, false
}

func TestAutopilotListsOnlyNonYonderServerProjects(t *testing.T) {
	e := newAutopilotEnv(t)
	st := e.state(t)
	if len(st.Projects) != 2 || st.Autostart {
		t.Fatalf("state = %+v", st)
	}
	if _, ok := st.of(e.yonder); ok {
		t.Fatal("a Yonder project is listed")
	}
	for _, p := range st.Projects {
		if !p.AgentsHeld || p.Covered || p.AutoMerge || len(p.DenyGlobs) != 0 || p.MaxLines != autopilot.DefaultMaxDiffLines {
			t.Fatalf("defaults: %+v", p)
		}
	}
	e.identity = false
	e.call(t, "GET", "/api/autopilot", "", http.StatusForbidden)
}

// TestAutopilotOnNeedsPasskey: turning autopilot on is refused without a passkey session (and
// without the owner's identity) and changes nothing; with it, agents are allowed, the autostart
// switch is on, a Yonder project is refused, an event per project and an alert are recorded.
func TestAutopilotOnNeedsPasskey(t *testing.T) {
	e := newAutopilotEnv(t)
	body := `{"ids":["` + e.a + `","` + e.b + `","` + e.yonder + `","nosuch","` + e.a + `"],"plan_routine":false}`

	e.passkey = false
	if rec := rdo(t, e.s, "POST", "/api/autopilot/on", body); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "passkey") {
		t.Fatalf("without a passkey: %d %s", rec.Code, rec.Body)
	}
	e.passkey, e.identity = true, false
	e.call(t, "POST", "/api/autopilot/on", body, http.StatusForbidden)
	if !e.held(t, e.a) || telegram.AutostartOn(e.s.DB) {
		t.Fatal("autopilot was turned on without authority")
	}
	if got := e.eventsOf(t, "autopilot"); len(got) != 1 || !strings.Contains(got[0], "refused") {
		t.Fatalf("the refusal is audited: %v", got)
	}

	e.identity = true
	var out struct {
		Results   []autopilotResult `json:"results"`
		Autostart bool              `json:"autostart"`
	}
	if err := json.Unmarshal(e.call(t, "POST", "/api/autopilot/on", body, 200), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 4 || !out.Results[0].OK || !out.Results[1].OK || out.Results[2].OK || out.Results[3].OK || !out.Autostart {
		t.Fatalf("results = %+v", out)
	}
	if !strings.Contains(out.Results[2].Error, "may cover") {
		t.Fatalf("the Yonder project's refusal: %+v", out.Results[2])
	}
	if e.held(t, e.a) || e.held(t, e.b) || !telegram.AutostartOn(e.s.DB) {
		t.Fatal("agents still held or autostart off")
	}
	n := 0
	for _, ev := range e.eventsOf(t, "autopilot") {
		if strings.Contains(ev, "autopilot turned on by owner@example.com") {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("on events = %d", n)
	}
	select {
	case title := <-e.alerted:
		if !strings.Contains(title, "autopilot") && !strings.Contains(title, "dispatch") {
			t.Fatalf("alert = %q", title)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no alert")
	}
	st := e.state(t)
	if i, _ := st.of(e.a); !st.Projects[i].Covered || st.Projects[i].AutoMerge {
		t.Fatalf("a is covered, auto-merge stays off: %+v", st.Projects[i])
	}
}

func TestAutopilotOnCreatesThePlanRoutineOnce(t *testing.T) {
	e := newAutopilotEnv(t)
	body := `{"ids":["` + e.a + `"],"plan_routine":true}`
	var out struct{ Results []autopilotResult }
	if err := json.Unmarshal(e.call(t, "POST", "/api/autopilot/on", body, 200), &out); err != nil || out.Results[0].Routine != "created" {
		t.Fatalf("first: %+v %v", out, err)
	}
	rs, _ := e.s.Routines.List()
	var plan *routines.Routine
	for i, r := range rs {
		if r.Kind == routines.KindPlan {
			plan = &rs[i]
		}
	}
	if plan == nil || plan.ProjectID != e.a || !plan.Autostart || plan.ReadyTarget != 3 || plan.MaxNew != 2 || plan.CapDayUSD <= 0 || plan.CreatedBy != "owner@example.com" {
		t.Fatalf("routine = %+v", plan)
	}
	if err := json.Unmarshal(e.call(t, "POST", "/api/autopilot/on", body, 200), &out); err != nil || out.Results[0].Routine != "exists" {
		t.Fatalf("second: %+v %v", out, err)
	}
	if rs2, _ := e.s.Routines.List(); len(rs2) != len(rs) {
		t.Fatal("a second plan routine was created")
	}
	if st := e.state(t); !st.Projects[0].PlanRoutine && !st.Projects[1].PlanRoutine {
		t.Fatalf("plan_routine not reported: %+v", st)
	}
	// no routines service: refused up front, agents untouched
	e2 := newAutopilotEnv(t)
	e2.s.Routines = nil
	e2.h = e2.s.Handler()
	e2.call(t, "POST", "/api/autopilot/on", `{"ids":["`+e2.a+`"],"plan_routine":true}`, http.StatusConflict)
	if !e2.held(t, e2.a) {
		t.Fatal("agents allowed by a refused request")
	}
}

func TestAutopilotOnRejectsBadBodies(t *testing.T) {
	e := newAutopilotEnv(t)
	e.call(t, "POST", "/api/autopilot/on", `{}`, http.StatusBadRequest)
	e.call(t, "POST", "/api/autopilot/on", `nope`, http.StatusBadRequest)
	e.call(t, "POST", "/api/autopilot/off", `{}`, http.StatusBadRequest)
	ids := make([]string, 201)
	for i := range ids {
		ids[i] = "x"
	}
	b, _ := json.Marshal(map[string]any{"ids": ids})
	e.call(t, "POST", "/api/autopilot/on", string(b), http.StatusBadRequest)
}

// TestAutopilotOffNeedsIdentityOnly: the safe direction works without a passkey session.
func TestAutopilotOffNeedsIdentityOnly(t *testing.T) {
	e := newAutopilotEnv(t)
	e.call(t, "POST", "/api/autopilot/on", `{"ids":["`+e.a+`","`+e.b+`"]}`, 200)
	e.call(t, "PUT", "/api/autopilot/projects/"+e.a+"/merge", `{"auto_merge":true,"daily_cap":3}`, 200)
	e.call(t, "PUT", "/api/autopilot/projects/"+e.b+"/merge", `{"auto_merge":true}`, 200)

	e.passkey = false
	e.call(t, "POST", "/api/autopilot/off", `{"ids":["`+e.a+`"]}`, 200)
	if !e.held(t, e.a) || autopilot.AutoMergeOn(e.s.DB, e.a) || e.held(t, e.b) || !autopilot.AutoMergeOn(e.s.DB, e.b) || !telegram.AutostartOn(e.s.DB) {
		t.Fatal("off for one project must hold it and turn its auto-merge off, nothing else")
	}
	if p, _ := autopilot.GetProject(e.s.DB, e.a); p.DailyCap != 3 {
		t.Fatalf("turning off dropped the limits: %+v", p)
	}
	e.call(t, "POST", "/api/autopilot/off", `{"all":true}`, 200)
	if !e.held(t, e.b) || autopilot.AutoMergeOn(e.s.DB, e.b) || telegram.AutostartOn(e.s.DB) {
		t.Fatal("off for all must hold every project, turn auto-merge and the autostart switch off")
	}
	e.identity = false
	e.call(t, "POST", "/api/autopilot/off", `{"all":true}`, http.StatusForbidden)
	n := 0
	for _, ev := range e.eventsOf(t, "autopilot") {
		if strings.Contains(ev, "autopilot turned off by owner@example.com") {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("off events = %d", n)
	}
}

func TestAutoMergeSwitch(t *testing.T) {
	e := newAutopilotEnv(t)
	path := "/api/autopilot/projects/" + e.a + "/merge"
	on := `{"auto_merge":true,"deny_globs":["docs/**"," *.sql "],"max_diff_lines":150,"max_files":4,"daily_cap":2}`

	// agents held: allow them first
	e.call(t, "PUT", path, on, http.StatusConflict)
	e.call(t, "POST", "/api/autopilot/on", `{"ids":["`+e.a+`"]}`, 200)

	// the passkey session is the authority
	e.passkey = false
	if rec := rdo(t, e.s, "PUT", path, on); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "passkey") {
		t.Fatalf("on without a passkey: %d %s", rec.Code, rec.Body)
	}
	if autopilot.AutoMergeOn(e.s.DB, e.a) {
		t.Fatal("auto-merge on without a passkey")
	}
	e.passkey = true
	e.identity = false
	e.call(t, "PUT", path, on, http.StatusForbidden)
	e.identity = true

	st := apState{}
	if err := json.Unmarshal(e.call(t, "PUT", path, on, 200), &st); err != nil {
		t.Fatal(err)
	}
	i, _ := st.of(e.a)
	p := st.Projects[i]
	if !p.AutoMerge || len(p.DenyGlobs) != 2 || p.DenyGlobs[1] != "*.sql" || p.MaxLines != 150 || p.MaxFiles != 4 || p.DailyCap != 2 {
		t.Fatalf("project = %+v", p)
	}
	if cfg, _ := autopilot.GetProject(e.s.DB, e.a); cfg.EnabledBy != "owner@example.com" {
		t.Fatalf("enabled by %q", cfg.EnabledBy)
	}
	// a changed limit is passkey authority too
	e.passkey = false
	e.call(t, "PUT", path, `{"auto_merge":true,"daily_cap":50}`, http.StatusForbidden)
	if cfg, _ := autopilot.GetProject(e.s.DB, e.a); cfg.DailyCap != 2 {
		t.Fatalf("limit changed without a passkey: %+v", cfg)
	}
	// off: identity only, limits kept
	e.call(t, "PUT", path, `{"auto_merge":false}`, 200)
	if cfg, _ := autopilot.GetProject(e.s.DB, e.a); cfg.AutoMerge || cfg.DailyCap != 2 {
		t.Fatalf("after off: %+v", cfg)
	}
	e.passkey = true

	// invalid limits, a Yonder project and a project not on the server
	e.call(t, "PUT", path, `{"auto_merge":true,"daily_cap":500}`, http.StatusBadRequest)
	e.call(t, "PUT", path, `{"auto_merge":true,"deny_globs":["a\nb"]}`, http.StatusBadRequest)
	e.call(t, "PUT", "/api/autopilot/projects/"+e.yonder+"/merge", on, http.StatusConflict)
	e.call(t, "PUT", "/api/autopilot/projects/nosuch/merge", on, http.StatusNotFound)
	setHomeRow(t, e.s, e.b, satellite.HomeLocal, false)
	e.call(t, "PUT", "/api/autopilot/projects/"+e.b+"/merge", on, http.StatusConflict)
	if autopilot.AutoMergeOn(e.s.DB, e.yonder) || autopilot.AutoMergeOn(e.s.DB, e.b) {
		t.Fatal("auto-merge was set where it must never be")
	}
	if got := e.eventsOf(t, "autopilot"); len(got) < 4 {
		t.Fatalf("events = %v", got)
	}
}

func TestAutopilotRoutesAreServerRoleOnly(t *testing.T) {
	s, _ := newServer(t) // local role
	rec := rdo(t, s, "GET", "/api/autopilot", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("the local role answers /api/autopilot: %d", rec.Code)
	}
}

// TestPauseByHandClearsTelegramsMarker: the owner's own pause or resume in the browser means a later
// /resume from Telegram no longer undoes it.
func TestPauseByHandClearsTelegramsMarker(t *testing.T) {
	e := newAutopilotEnv(t)
	if changed, err := telegram.Pause(e.s.DB, "telegram:1"); err != nil || !changed {
		t.Fatal(changed, err)
	}
	e.call(t, "POST", "/api/dispatch/pause", `{}`, 200)
	if settings.Bool(e.s.DB, settings.KeyTelegramPaused, false) || !settings.Bool(e.s.DB, settings.KeyDispatchPaused, false) {
		t.Fatal("Alex's pause must be his, not Telegram's")
	}
	if err := telegram.Resume(e.s.DB, "telegram:1"); err == nil {
		t.Fatal("/resume undid Alex's pause")
	}
	e.call(t, "POST", "/api/dispatch/resume", `{}`, 200)
	if settings.Bool(e.s.DB, settings.KeyDispatchPaused, true) {
		t.Fatal("still paused")
	}
}

// TestTelegramCreateSwitch: "Telegram may create projects" is off by default; turning it on needs a
// passkey session (and is audited and alerted); turning it off needs identity only; the cap is bounded.
func TestTelegramCreateSwitch(t *testing.T) {
	e := newAutopilotEnv(t)
	type view struct {
		On      bool `json:"telegram_create"`
		Cap     int  `json:"telegram_create_cap"`
		Today   int  `json:"telegram_created_today"`
		Default struct {
			Cap int `json:"telegram_create_cap"`
		} `json:"defaults"`
	}
	get := func(body []byte) (v view) {
		t.Helper()
		if err := json.Unmarshal(body, &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := get(e.call(t, "GET", "/api/autopilot", "", 200)); v.On || v.Cap != 3 || v.Default.Cap != 3 || v.Today != 0 {
		t.Fatalf("defaults = %+v", v)
	}
	on := `{"on":true,"daily_cap":2}`

	e.passkey = false
	if rec := rdo(t, e.s, "PUT", "/api/autopilot/telegram-create", on); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "passkey") {
		t.Fatalf("without a passkey: %d %s", rec.Code, rec.Body)
	}
	e.passkey, e.identity = true, false
	e.call(t, "PUT", "/api/autopilot/telegram-create", on, http.StatusForbidden)
	if orchestrator.TelegramCreateOn(e.s.DB) {
		t.Fatal("turned on without authority")
	}
	e.identity = true
	e.call(t, "PUT", "/api/autopilot/telegram-create", `{"on":true,"daily_cap":99}`, http.StatusBadRequest)
	e.call(t, "PUT", "/api/autopilot/telegram-create", `{"daily_cap":2}`, http.StatusBadRequest)

	if v := get(e.call(t, "PUT", "/api/autopilot/telegram-create", on, 200)); !v.On || v.Cap != 2 {
		t.Fatalf("after on = %+v", v)
	}
	select {
	case title := <-e.alerted:
		if !strings.Contains(title, "project creation") {
			t.Fatalf("alert = %q", title)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no alert")
	}
	if n := len(e.eventsOf(t, "telegram")); n < 1 {
		t.Fatal("no audit event")
	}

	// off: identity only; the cap is kept
	e.passkey = false
	if v := get(e.call(t, "PUT", "/api/autopilot/telegram-create", `{"on":false}`, 200)); v.On || v.Cap != 2 {
		t.Fatalf("after off = %+v", v)
	}
	e.identity = false
	e.call(t, "PUT", "/api/autopilot/telegram-create", `{"on":false}`, http.StatusForbidden)
}

// TestOffForAllAlsoStopsProjectCreation: the kill switch takes every authority back at once.
func TestOffForAllAlsoStopsProjectCreation(t *testing.T) {
	e := newAutopilotEnv(t)
	e.call(t, "PUT", "/api/autopilot/telegram-create", `{"on":true}`, 200)
	e.call(t, "POST", "/api/autopilot/on", `{"ids":["`+e.a+`"]}`, 200)
	e.passkey = false
	e.call(t, "POST", "/api/autopilot/off", `{"all":true}`, 200)
	if orchestrator.TelegramCreateOn(e.s.DB) || telegram.AutostartOn(e.s.DB) {
		t.Fatal("the kill switch left something on")
	}
}

// TestProductionLineAutoMerge: a project whose base branch is not main or dev is a production line.
// Turning auto-merge on needs the second confirmation naming the branch (on top of the passkey), the
// confirmation is audited and shown, the master switch never turns auto-merge on, and turning it off
// (identity only) takes the confirmation away.
func TestProductionLineAutoMerge(t *testing.T) {
	e := newAutopilotEnv(t)
	pb, err := projects.Get(e.s.DB, e.b)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", pb.Path, "checkout", "-q", "-b", "server-production-state").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	// T-49: the base branch is the one the project's home records
	if _, err := e.s.DB.Exec(`UPDATE project_home SET base_branch = 'server-production-state' WHERE project_id = ?`, e.b); err != nil {
		t.Fatal(err)
	}
	type proj struct {
		ID         string  `json:"id"`
		Base       string  `json:"base_branch"`
		Production bool    `json:"production"`
		Set        *bool   `json:"production_set"`
		Confirmed  bool    `json:"production_confirmed"`
		AckBy      string  `json:"production_ack_by"`
		AckAt      *string `json:"production_ack_at"`
		AutoMerge  bool    `json:"auto_merge"`
	}
	list := func() map[string]proj {
		t.Helper()
		var v struct{ Projects []proj }
		if err := json.Unmarshal(e.call(t, "GET", "/api/autopilot", "", 200), &v); err != nil {
			t.Fatal(err)
		}
		m := map[string]proj{}
		for _, p := range v.Projects {
			m[p.ID] = p
		}
		return m
	}
	ps := list()
	if ps[e.a].Base != "main" || ps[e.a].Production || ps[e.b].Base != "server-production-state" || !ps[e.b].Production || ps[e.b].Set != nil {
		t.Fatalf("projects = %+v", ps)
	}

	// the master switch allows agents and autostart but never turns auto-merge on
	e.call(t, "POST", "/api/autopilot/on", `{"ids":["`+e.a+`","`+e.b+`"]}`, 200)
	if autopilot.AutoMergeOn(e.s.DB, e.a) || autopilot.AutoMergeOn(e.s.DB, e.b) {
		t.Fatal("the master switch turned auto-merge on")
	}

	path := "/api/autopilot/projects/" + e.b + "/merge"
	// without the confirmation, and with one for another branch: refused, naming the branch
	for _, body := range []string{`{"auto_merge":true}`, `{"auto_merge":true,"confirm_production":"main"}`} {
		rec := rdo(t, e.s, "PUT", path, body)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "server-production-state of") || !strings.Contains(rec.Body.String(), "production line") {
			t.Fatalf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	if autopilot.AutoMergeOn(e.s.DB, e.b) {
		t.Fatal("auto-merge on without the confirmation")
	}
	// the confirmation alone is not authority: a TOTP session is refused first
	e.passkey = false
	e.call(t, "PUT", path, `{"auto_merge":true,"confirm_production":"server-production-state"}`, http.StatusForbidden)
	e.passkey = true
	e.call(t, "PUT", path, `{"auto_merge":true,"confirm_production":"server-production-state"}`, 200)
	if p := list()[e.b]; !p.AutoMerge || !p.Confirmed || p.AckBy != "owner@example.com" || p.AckAt == nil {
		t.Fatalf("after confirming = %+v", p)
	}
	found := false
	for _, ev := range e.eventsOf(t, "autopilot") {
		found = found || strings.Contains(ev, "PRODUCTION LINE: Baton may merge into server-production-state of") && strings.Contains(ev, "confirmed by owner@example.com")
	}
	if !found {
		t.Fatal("the exception is not in the audit")
	}

	// a project on main needs no confirmation unless the owner flags it
	pathA := "/api/autopilot/projects/" + e.a + "/merge"
	e.call(t, "PUT", pathA, `{"auto_merge":true,"production":true}`, http.StatusConflict)
	e.call(t, "PUT", pathA, `{"auto_merge":true,"production":true,"confirm_production":"main"}`, 200)
	if p := list()[e.a]; !p.Production || p.Set == nil || !*p.Set || !p.Confirmed {
		t.Fatalf("flagged main = %+v", p)
	}
	e.call(t, "PUT", pathA, `{"auto_merge":true,"production":false}`, 200)
	if p := list()[e.a]; p.Production || p.Confirmed {
		t.Fatalf("unflagged main = %+v", p)
	}

	// off: identity only, and the confirmation goes
	e.passkey = false
	e.call(t, "PUT", path, `{"auto_merge":false}`, 200)
	if p := list()[e.b]; p.AutoMerge || p.Confirmed || p.AckAt != nil {
		t.Fatalf("after off = %+v", p)
	}
}

// TestStepUpIsNeededToSwitchAuthorityOn: a passkey session whose last assertion is older than five
// minutes cannot turn autopilot, auto-merge, project creation from Telegram or the resume after
// Stop all on; the refusal says "step_up" so the UI can prompt, nothing changes, and turning things
// off needs no step-up.
func TestStepUpIsNeededToSwitchAuthorityOn(t *testing.T) {
	e := newAutopilotEnv(t)
	e.call(t, "POST", "/api/autopilot/on", `{"ids":["`+e.a+`"]}`, 200)
	e.fresh = false
	steps := []struct{ method, path, body string }{
		{"POST", "/api/autopilot/on", `{"ids":["` + e.b + `"]}`},
		{"PUT", "/api/autopilot/projects/" + e.a + "/merge", `{"auto_merge":true}`},
		{"PUT", "/api/autopilot/telegram-create", `{"on":true}`},
		{"POST", "/api/autopilot/resume", `{}`},
	}
	for _, st := range steps {
		rec := rdo(t, e.s, st.method, st.path, st.body)
		var out struct {
			Error  string `json:"error"`
			StepUp bool   `json:"step_up"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusForbidden || !out.StepUp || !strings.Contains(out.Error, "step-up") {
			t.Fatalf("%s %s: %d %s", st.method, st.path, rec.Code, rec.Body)
		}
	}
	if !e.held(t, e.b) || autopilot.AutoMergeOn(e.s.DB, e.a) || orchestrator.TelegramCreateOn(e.s.DB) {
		t.Fatal("a switch changed without a fresh assertion")
	}
	// the safe direction needs none
	e.call(t, "PUT", "/api/autopilot/projects/"+e.a+"/merge", `{"auto_merge":false}`, 200)
	e.call(t, "PUT", "/api/autopilot/telegram-create", `{"on":false}`, 200)
	e.call(t, "POST", "/api/autopilot/off", `{"all":true}`, 200)
	e.call(t, "POST", "/api/autopilot/stop", `{}`, 200)
	// and a fresh assertion lets the switches through again
	e.fresh = true
	e.call(t, "POST", "/api/autopilot/resume", `{}`, 200)
	e.call(t, "POST", "/api/autopilot/on", `{"ids":["`+e.b+`"]}`, 200)
	found := false
	for _, ev := range e.eventsOf(t, "autopilot") {
		found = found || strings.Contains(ev, "no passkey assertion in the last 5 minutes")
	}
	if !found {
		t.Fatal("the refusals are not audited")
	}
}

// TestStopAllAndResume: Stop all needs identity only, sets the kill switch and the pause, is
// alerted and audited; autopilot cannot be turned on while stopped; resuming needs the passkey
// (fresh) and clears both; the owner's own pause stays his when Telegram's /resume runs.
func TestStopAllAndResume(t *testing.T) {
	e := newAutopilotEnv(t)
	e.call(t, "POST", "/api/autopilot/on", `{"ids":["`+e.a+`"]}`, 200)
	e.passkey, e.fresh = false, false
	var out struct {
		Cancelled int `json:"cancelled"`
	}
	if err := json.Unmarshal(e.call(t, "POST", "/api/autopilot/stop", `{}`, 200), &out); err != nil {
		t.Fatal(err)
	}
	if !autopilot.Off(e.s.DB) || !settings.Bool(e.s.DB, settings.KeyDispatchPaused, false) || settings.Bool(e.s.DB, settings.KeyTelegramPaused, false) {
		t.Fatal("Stop all must set the kill switch and Alex's own pause")
	}
	var v struct {
		Stopped bool `json:"stopped"`
		Paused  bool `json:"paused"`
	}
	if err := json.Unmarshal(e.call(t, "GET", "/api/autopilot", "", 200), &v); err != nil || !v.Stopped || !v.Paused {
		t.Fatalf("view = %+v %v", v, err)
	}
	e.passkey, e.fresh = true, true
	e.call(t, "POST", "/api/autopilot/on", `{"ids":["`+e.b+`"]}`, http.StatusConflict)
	if err := telegram.Resume(e.s.DB, "telegram:1"); err == nil {
		t.Fatal("/resume undid Alex's Stop all pause")
	}
	// dispatcher resume (identity) does not clear the kill switch
	e.passkey, e.fresh = false, false
	e.call(t, "POST", "/api/dispatch/resume", `{}`, 200)
	if !autopilot.Off(e.s.DB) {
		t.Fatal("resuming the dispatcher cleared the kill switch")
	}
	// resuming the autopilot needs the passkey
	rec := rdo(t, e.s, "POST", "/api/autopilot/resume", `{}`)
	if rec.Code != http.StatusForbidden || !autopilot.Off(e.s.DB) {
		t.Fatalf("resume without a passkey: %d", rec.Code)
	}
	e.passkey, e.fresh = true, true
	e.call(t, "POST", "/api/autopilot/resume", `{}`, 200)
	if autopilot.Off(e.s.DB) || settings.Bool(e.s.DB, settings.KeyDispatchPaused, false) {
		t.Fatal("resume left the switch or the pause set")
	}
	select {
	case title := <-e.alerted:
		_ = title
	case <-time.After(2 * time.Second):
		t.Fatal("no alert")
	}
	e.identity = false
	e.call(t, "POST", "/api/autopilot/stop", `{}`, http.StatusForbidden)
}

// TestRevertEndpoint: identity is enough (undoing is the safe direction); the review id is
// required; the service's refusals map to 404 and 409; who is the owner's identity, never a body field.
func TestRevertEndpoint(t *testing.T) {
	e := newAutopilotEnv(t)
	var got []string
	var failure error
	e.s.AutopilotRevert = func(_ context.Context, id int64, who string) error {
		got = append(got, fmt.Sprintf("%d by %s", id, who))
		return failure
	}
	e.passkey, e.fresh = false, false
	e.call(t, "POST", "/api/autopilot/revert", `{}`, 400)
	e.call(t, "POST", "/api/autopilot/revert", `{"review_id":-1}`, 400)
	e.call(t, "POST", "/api/autopilot/revert", `{"review_id":5,"who":"someone else"}`, 200)
	if len(got) != 1 || !strings.HasPrefix(got[0], "5 by ") || strings.Contains(got[0], "someone else") {
		t.Fatalf("calls = %v", got)
	}
	for _, c := range []struct {
		err  error
		want int
	}{
		{autopilot.ErrNoSuchMerge, 404}, {autopilot.ErrAlreadyReverted, 409}, {review.ErrRevertConflict, 409},
		{review.ErrMainMoved, 409}, {errors.New("boom"), 500}, {review.ErrFollowUp, 200},
	} {
		failure = c.err
		e.call(t, "POST", "/api/autopilot/revert", `{"review_id":5}`, c.want)
	}
	e.s.AutopilotRevert = nil
	e.call(t, "POST", "/api/autopilot/revert", `{"review_id":5}`, 409)
	e.identity = false
	e.call(t, "POST", "/api/autopilot/revert", `{"review_id":5}`, http.StatusForbidden)
}

// TestReviewAllSwitch (T-73): the AI review for every project is on by default; off needs identity
// only, on again a passkey session; both are audited and alerted.
func TestReviewAllSwitch(t *testing.T) {
	e := newAutopilotEnv(t)
	if !autopilot.ReviewAllOn(e.s.DB) || !strings.Contains(string(e.call(t, "GET", "/api/autopilot", "", 200)), `"review_all":true`) {
		t.Fatal("not on by default")
	}
	e.passkey = false
	e.call(t, "PUT", "/api/autopilot/review-all", `{"on":false}`, 200)
	if autopilot.ReviewAllOn(e.s.DB) {
		t.Fatal("still on")
	}
	select {
	case title := <-e.alerted:
		if !strings.Contains(title, "AI review for every project off") {
			t.Fatalf("alert = %q", title)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no alert")
	}
	if rec := rdo(t, e.s, "PUT", "/api/autopilot/review-all", `{"on":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("on without a passkey: %d %s", rec.Code, rec.Body)
	}
	e.passkey = true
	e.call(t, "PUT", "/api/autopilot/review-all", `{"on":true}`, 200)
	e.call(t, "PUT", "/api/autopilot/review-all", `{}`, http.StatusBadRequest)
	if !autopilot.ReviewAllOn(e.s.DB) || len(e.eventsOf(t, "autopilot")) < 2 {
		t.Fatal("not on again, or not audited")
	}
	e.identity = false
	e.call(t, "PUT", "/api/autopilot/review-all", `{"on":false}`, http.StatusForbidden)
}
