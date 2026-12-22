package web

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"baton/internal/agents"
	"baton/internal/config"
	"baton/internal/connectors"
	"baton/internal/credentials"
	"baton/internal/satellite"
)

// Stage 3 additions to the UI contract (web/src/api.ts). They are absent in
// the local role, so a local-role UI is unchanged.
const (
	keysSystemServer  = keysSystem + " forgejo links satellites server syncthing where"
	keysProjectDetail = "brain gate_runs policy project"
	keysDetailServer  = keysProjectDetail + " dispatch_hold home home_actions sync upload"
	keysSummary       = "current decisions id last_activity name profile stack status tool"
	keysOverviewCard  = keysSummary + " agents"
	keysSyncStatus    = "ahead at behind paused reason"
	keysHealthz       = "status"
)

func serverRole(t *testing.T, s *Server) {
	t.Helper()
	s.Cfg.Role = config.RoleServer
	s.Cfg.Server.PublicHost = "baton.example.com"
	s.Connectors = &connectors.Registry{DB: s.DB, Creds: credentials.NewMemory(), Now: s.Now}
}

func setHomeRow(t *testing.T, s *Server, projectID, home string, upload bool) {
	t.Helper()
	if _, err := s.DB.Exec(`INSERT INTO project_home (project_id, home, upload) VALUES (?, ?, ?)
		ON CONFLICT(project_id) DO UPDATE SET home = excluded.home, upload = excluded.upload`, projectID, home, upload); err != nil {
		t.Fatal(err)
	}
}

func TestStage3ContractLocalRoleUnchanged(t *testing.T) {
	s, p := newServer(t)
	fixedNow(s, time.Now())
	h := s.Handler()
	wantKeys(t, "SystemStatus", getJSON(t, h, "/api/system"), keysSystem)
	d := getJSON(t, h, "/api/projects/"+p.ID)
	wantKeys(t, "ProjectDetail", d, keysProjectDetail)
	wantKeys(t, "ProjectDetail.project", d["project"], keysSummary+" path tracked work") // the fixture is a work project
	ov := getJSON(t, h, "/api/overview")
	for _, c := range list(t, ov["projects"]) {
		keys := keysOverviewCard
		if obj(c)["profile"] == "yonder" {
			keys += " work"
		}
		wantKeys(t, "overview project", c, keys)
	}
	if rec := do(t, h, "GET", "/healthz", ""); rec.Header().Get("Content-Type") == "application/json" {
		t.Fatalf("local role grew /healthz: %d %s", rec.Code, rec.Body)
	}
}

func TestStage3ContractServerRole(t *testing.T) {
	s, alpha := newServer(t)
	now := fixedNow(s, time.Now())
	serverRole(t, s)
	beta := gitProject(t, s)
	setHomeRow(t, s, beta.ID, satellite.HomeServer, false)
	if _, err := s.DB.Exec(`UPDATE project_home SET sync_state = 'paused', sync_detail = '{"ahead":1,"behind":2,"reason":"conflict in main.go"}', synced_at = ? WHERE project_id = ?`,
		now.Add(-time.Minute).Unix(), beta.ID); err != nil {
		t.Fatal(err)
	}
	s.Runtime = &Runtime{}
	s.Runtime.Synced(now.Add(-30*time.Second), nil)
	sat := &satellite.Server{DB: s.DB, Cfg: s.Cfg, Now: s.Now}
	dev, _, err := sat.PairDevice("macbook")
	if err != nil {
		t.Fatal(err)
	}
	apply(t, s, agents.HookEvent{TS: now.Add(-time.Minute), Event: "PreToolUse", Session: "s-vm", Cwd: beta.Path, ToolName: "Edit", Action: "Edit a.go"})
	macSession := satellite.SessionPayload{Tool: "claude", Session: "s-mac", ProjectID: "mac-local", Project: "shop", State: "approval",
		StateSince: now.Add(-2 * time.Minute).Unix(), LastSeen: now.Add(-2 * time.Minute).Unix(), Origin: "owner", USD: 0.25}
	b, _ := json.Marshal(macSession)
	storeSat(t, s.DB, dev, satellite.BatchItem{Kind: satellite.KindSession, Payload: b}, now)
	h := s.Handler()

	sys := getJSON(t, h, "/api/system")
	wantKeys(t, "SystemStatus (server)", sys, keysSystemServer)
	wantKeys(t, "server", sys["server"], "public_host role")
	wantKeys(t, "forgejo", sys["forgejo"], "last_sync ok")
	wantKeys(t, "syncthing", sys["syncthing"], "last state")
	if sv := obj(sys["server"]); sv["role"] != "server" || sv["public_host"] != "baton.example.com" {
		t.Fatalf("server = %v", sv)
	}
	if f := obj(sys["forgejo"]); f["ok"] != true || f["last_sync"] != rfcOf(now.Add(-30*time.Second)) {
		t.Fatalf("forgejo = %v", f)
	}
	if st := obj(sys["syncthing"]); st["state"] != "unset" || st["last"] != nil {
		t.Fatalf("syncthing = %v", st)
	}
	sats := list(t, sys["satellites"])
	if len(sats) != 1 {
		t.Fatalf("satellites = %v", sats)
	}
	wantKeys(t, "satellite", sats[0], "last_seen name")
	if obj(sats[0])["name"] != "macbook" {
		t.Fatalf("satellite = %v", sats[0])
	}

	d := getJSON(t, h, "/api/projects/"+beta.ID)
	wantKeys(t, "ProjectDetail (server)", d, keysDetailServer)
	wantKeys(t, "ProjectDetail.project (server)", d["project"], keysSummary+" home path tracked")
	wantKeys(t, "SyncStatus", d["sync"], keysSyncStatus)
	if d["home"] != "server" || d["upload"] != false {
		t.Fatalf("home/upload = %v/%v", d["home"], d["upload"])
	}
	if sy := obj(d["sync"]); sy["paused"] != true || sy["reason"] != "conflict in main.go" || sy["at"] != rfcOf(now.Add(-time.Minute)) {
		t.Fatalf("sync = %v", sy)
	}
	if d := getJSON(t, h, "/api/projects/"+alpha.ID); d["home"] != "local" || d["sync"] != nil {
		t.Fatalf("a project not homed on the server: home %v sync %v", d["home"], d["sync"])
	}

	ov := getJSON(t, h, "/api/overview")
	homes := map[string]any{}
	for _, c := range list(t, ov["projects"]) {
		keys := keysOverviewCard + " home"
		if obj(c)["profile"] == "yonder" {
			keys += " work"
		}
		wantKeys(t, "overview project (server)", c, keys)
		homes[obj(c)["name"].(string)] = obj(c)["home"]
	}
	if homes["beta"] != "server" {
		t.Fatalf("overview homes = %v", homes)
	}

	ag := list(t, getJSON(t, h, "/api/agents")["sessions"])
	var got []string
	for _, a := range ag {
		wantKeys(t, "AgentSession (server)", a, keysAgentSession+" source where")
		got = append(got, obj(a)["session"].(string)+"="+obj(a)["source"].(string)+"/"+obj(a)["state"].(string))
	}
	if want := []string{"s-mac=mac/approval", "s-vm=vm/working"}; !slices.Equal(got, want) {
		t.Fatalf("sessions = %v, want %v", got, want)
	}
	if m := obj(ag[0]); m["project_id"] != "" || m["project"] != "shop" || m["usd"] != 0.25 {
		t.Fatalf("mac session = %v (an unmapped Mac project has no server id)", m)
	}

	rec := do(t, h, "GET", "/healthz", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz: %d %s", rec.Code, rec.Body)
	}
	var hz map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &hz); err != nil {
		t.Fatal(err)
	}
	wantKeys(t, "healthz", hz, keysHealthz)
	if hz["status"] != "ok" {
		t.Fatalf("healthz = %v", hz)
	}
	// Unauthenticated: only ok or not ok, nothing about the version, connectors or sync state.
	for _, leak := range []string{"beta", "alpha", "macbook", beta.Path, "version", "connectors", "sync", "syncthing"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Fatalf("healthz names %q: %s", leak, rec.Body)
		}
	}
}

func TestStage3SatelliteRoleSources(t *testing.T) {
	s, p := newServer(t)
	now := fixedNow(s, time.Now())
	s.Cfg.Role = config.RoleSatellite
	apply(t, s, agents.HookEvent{TS: now.Add(-time.Minute), Event: "PreToolUse", Session: "s-1", Cwd: p.Path, ToolName: "Edit", Action: "Edit a.go"})
	ag := list(t, getJSON(t, s.Handler(), "/api/agents")["sessions"])
	if len(ag) != 1 || obj(ag[0])["source"] != "mac" {
		t.Fatalf("satellite sessions = %v", ag)
	}
	d := getJSON(t, s.Handler(), "/api/projects/"+p.ID)
	if d["home"] != "mac" || d["sync"] != nil || d["upload"] != false {
		t.Fatalf("satellite detail home/sync/upload = %v %v %v", d["home"], d["sync"], d["upload"])
	}
	if _, ok := getJSON(t, s.Handler(), "/api/system")["server"]; ok {
		t.Fatal("server health items in the satellite role")
	}
}

func storeSat(t *testing.T, db interface{ Begin() (*sql.Tx, error) }, device string, it satellite.BatchItem, now time.Time) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := satellite.StoreBatchItem(tx, "yonder", device, it, now); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// TestSatelliteRefusesHomedWrites: on the Mac, the backlog of a project
// homed on the server is not written and its agents do not run here (409);
// the server writes its own.
func TestSatelliteRefusesHomedWrites(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	s.Cfg.Role = config.RoleSatellite
	beta := gitProject(t, s)
	setHomeRow(t, s, beta.ID, satellite.HomeServer, false)
	h := s.Handler()
	for _, r := range []struct{ path, body string }{
		{"/api/items", `{"project":"` + beta.ID + `","title":"x"}`},
		{"/api/items/" + beta.ID + "/T-1/move", `{"status":"blocked","note":"Blocked: x"}`},
		{"/api/decisions/" + beta.ID + "/D-1", `{"answer":"a"}`},
		{"/api/runs/" + beta.ID + "/T-1", `{}`},
		{"/api/reviews/" + beta.ID + "/T-1/merge", `{}`},
	} {
		rec := do(t, h, "POST", r.path, r.body)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "homed on the server") {
			t.Errorf("POST %s: %d %s, want 409 homed on the server", r.path, rec.Code, rec.Body)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(beta.Path, "BACKLOG.md")); strings.Contains(string(b), "- [ ] T-2 x") || !strings.Contains(string(b), "## Ready\n\n- [ ] T-1") {
		t.Fatalf("the Mac wrote a server-homed backlog:\n%s", b)
	}
	s.Cfg.Role = config.RoleServer
	if rec := do(t, s.Handler(), "POST", "/api/items", `{"project":"`+beta.ID+`","title":"x"}`); rec.Code != http.StatusOK {
		t.Fatalf("the server writes its own projects: %d %s", rec.Code, rec.Body)
	}
}

// TestDispatchHoldRoute: The owner allows (and holds again) a server-homed
// project's agents from the browser; the project detail shows the hold.
func TestDispatchHoldRoute(t *testing.T) {
	s, alpha := newServer(t)
	fixedNow(s, time.Now())
	serverRole(t, s)
	beta := gitProject(t, s)
	setHomeRow(t, s, beta.ID, satellite.HomeServer, false)
	if err := satellite.SetDispatchHold(s.DB, beta.ID, true); err != nil {
		t.Fatal(err)
	}
	s.Identity = func(*http.Request) (string, bool) { return "owner@example.com", true }
	s.Passkey = func(*http.Request) bool { return true }
	s.PasskeyFresh = func(*http.Request) bool { return true }
	h := s.Handler()
	if d := getJSON(t, h, "/api/projects/"+beta.ID); d["dispatch_hold"] != true {
		t.Fatalf("dispatch_hold = %v, want true", d["dispatch_hold"])
	}
	for _, hold := range []bool{false, true} {
		body := `{"hold":false}`
		if hold {
			body = `{"hold":true}`
		}
		if rec := do(t, h, "POST", "/api/projects/"+beta.ID+"/dispatch-hold", body); rec.Code != http.StatusOK {
			t.Fatalf("dispatch-hold %s: %d %s", body, rec.Code, rec.Body)
		}
		if hm, _ := satellite.GetHome(s.DB, beta.ID); hm.DispatchHold != hold {
			t.Fatalf("hold = %v, want %v", hm.DispatchHold, hold)
		}
		if d := getJSON(t, h, "/api/projects/"+beta.ID); d["dispatch_hold"] != hold {
			t.Fatalf("detail dispatch_hold = %v, want %v", d["dispatch_hold"], hold)
		}
	}
	if rec := do(t, h, "POST", "/api/projects/"+beta.ID+"/dispatch-hold", `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing hold: %d", rec.Code)
	}
	if rec := do(t, h, "POST", "/api/projects/"+alpha.ID+"/dispatch-hold", `{"hold":false}`); rec.Code != http.StatusConflict {
		t.Fatalf("hold of a project not homed on the server: %d %s", rec.Code, rec.Body)
	}
	if d := getJSON(t, h, "/api/projects/"+alpha.ID); d["dispatch_hold"] != nil {
		t.Fatalf("dispatch_hold on a local project: %v", d["dispatch_hold"])
	}
}
