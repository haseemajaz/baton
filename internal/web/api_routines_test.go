package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/projects"
	"baton/internal/routines"
	"baton/internal/satellite"
)

type routineRunner struct{}

func (routineRunner) RunRoutine(_ context.Context, job dispatch.RoutineJob) (dispatch.RoutineResult, error) {
	return dispatch.RoutineResult{Text: "the report", Run: dispatch.Run{ID: "r-1-x", ProjectID: job.ProjectID, State: dispatch.StateDone, USD: 0.25}}, nil
}

// routineServer is a server-role Server with a routines service, a private git project and a Yonder one.
func routineServer(t *testing.T) (s *Server, priv, yonder projects.Project, alerts func() []string) {
	t.Helper()
	s, _ = newServer(t) // its alpha is a non-git Yonder project
	s.Cfg.Role = config.RoleServer
	s.Cfg.Server.PublicHost = "baton.example.com"
	mk := func(name, profile string) projects.Project {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init"}} {
			if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
		p := projects.Project{ID: projects.ID(dir), Path: dir, Name: name, Profile: profile, Git: true, Track: projects.TrackTracked}
		if _, err := projects.Sync(s.DB, []projects.Project{p}); err != nil {
			t.Fatal(err)
		}
		if err := projects.SetTrack(s.DB, p.ID, projects.TrackTracked); err != nil {
			t.Fatal(err)
		}
		return p
	}
	priv, yonder = mk("trading-bot", "private"), mk("tools", "yonder")
	s.Routines = &routines.Service{DB: s.DB, Cfg: s.Cfg, Runner: routineRunner{}, Actions: actions.Deps{DB: s.DB},
		Now: func() time.Time { return time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC) }}
	s.Identity = func(*http.Request) (string, bool) { return "owner@example.com", true }
	s.Passkey = func(*http.Request) bool { return true }
	var mu sync.Mutex
	var got []string
	s.Alert = func(title, body string) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, title+": "+body)
		return nil
	}
	return s, priv, yonder, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

func rdo(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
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

func reportBody(p projects.Project) string {
	return `{"name":"Weekly research","kind":"report","project_id":"` + p.ID + `","schedule":{"kind":"weekly","weekday":6,"time":"10:00"},"size":"m","instructions":"Research."}`
}

func TestRoutinesCRUDRoundTrip(t *testing.T) {
	s, priv, _, alerts := routineServer(t)
	rec := rdo(t, s, "POST", "/api/routines", reportBody(priv))
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created routineJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID == 0 || created.Project != "trading-bot" || created.NextRun == nil || created.ScheduleText != "Saturdays at 10:00" {
		t.Fatalf("created = %+v, %v", created, err)
	}
	path := "/api/routines/" + itoa(created.ID)

	rec = rdo(t, s, "GET", "/api/routines", "")
	var list struct {
		Routines []routineJSON        `json:"routines"`
		Projects []routineProjectJSON `json:"projects"`
		Passkey  bool                 `json:"passkey_needed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || rec.Code != 200 || len(list.Routines) != 1 || !list.Passkey {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	names := map[string]bool{}
	for _, p := range list.Projects {
		names[p.Name] = true
	}
	if !names["trading-bot"] || !names["tools"] || names["alpha"] {
		t.Errorf("project options = %+v (alpha has no git repo)", list.Projects)
	}

	rec = rdo(t, s, "PUT", path, strings.Replace(reportBody(priv), "Weekly research", "Renamed", 1))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Renamed") {
		t.Fatalf("edit: %d %s", rec.Code, rec.Body)
	}
	rec = rdo(t, s, "POST", path+"/pause", `{"paused":true}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"paused":true`) || !strings.Contains(rec.Body.String(), `"next_run":null`) {
		t.Fatalf("pause: %d %s", rec.Code, rec.Body)
	}
	rec = rdo(t, s, "POST", path+"/run", `{}`)
	if rec.Code != 202 {
		t.Fatalf("run now: %d %s", rec.Code, rec.Body)
	}
	s.Routines.Wait()
	rec = rdo(t, s, "GET", path+"/runs", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"result":"the report"`) || !strings.Contains(rec.Body.String(), `"origin":"manual"`) {
		t.Fatalf("runs: %d %s", rec.Code, rec.Body)
	}
	if rec := rdo(t, s, "GET", path+"/runs?limit=0", ""); rec.Code != 400 {
		t.Errorf("limit 0 = %d", rec.Code)
	}
	if rec := rdo(t, s, "DELETE", path, `{}`); rec.Code != 200 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if rec := rdo(t, s, "GET", path+"/runs", ""); rec.Code != 404 {
		t.Errorf("runs of a deleted routine = %d", rec.Code)
	}
	// Every change told the owner out of band (create, edit, pause, delete).
	time.Sleep(50 * time.Millisecond)
	if len(alerts()) != 4 || !strings.HasPrefix(alerts()[0], "Routine created") {
		t.Errorf("alerts = %v", alerts())
	}
}

// A session that did not sign in with a passkey, and a caller with no the owner identity, change nothing;
// a TOTP session may still look and press Run.
func TestRoutineAuthRefusals(t *testing.T) {
	s, priv, _, _ := routineServer(t)
	rec := rdo(t, s, "POST", "/api/routines", reportBody(priv))
	var created routineJSON
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	path := "/api/routines/" + itoa(created.ID)

	changes := []struct{ method, path, body string }{
		{"POST", "/api/routines", reportBody(priv)},
		{"PUT", path, reportBody(priv)},
		{"POST", path + "/pause", `{"paused":true}`},
		{"DELETE", path, `{}`},
	}
	// A session without a passkey (TOTP, recovery code).
	s.Passkey = func(*http.Request) bool { return false }
	for _, c := range changes {
		rec := rdo(t, s, c.method, c.path, c.body)
		if rec.Code != 403 || !strings.Contains(rec.Body.String(), "passkey") {
			t.Errorf("%s %s without a passkey = %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
	s.Passkey = nil
	for _, c := range changes {
		if rec := rdo(t, s, c.method, c.path, c.body); rec.Code != 403 {
			t.Errorf("%s %s without a passkey checker = %d", c.method, c.path, rec.Code)
		}
	}
	if rs, _ := s.Routines.List(); len(rs) != 1 || rs[0].Paused || rs[0].Name != "Weekly research" {
		t.Errorf("a refused change went through: %+v", rs)
	}
	// The refusal is on the audit trail.
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = 'routine' AND text LIKE '%refused%passkey%'`).Scan(&n)
	if n == 0 {
		t.Error("no refusal event")
	}
	// Reading and Run now need only the owner's identity.
	if rec := rdo(t, s, "GET", "/api/routines", ""); rec.Code != 200 {
		t.Errorf("GET = %d", rec.Code)
	}
	if rec := rdo(t, s, "POST", path+"/run", `{}`); rec.Code != 202 {
		t.Errorf("run now = %d %s", rec.Code, rec.Body)
	}
	s.Routines.Wait()
	// A device token or an anonymous caller reads and does nothing.
	s.Passkey = func(*http.Request) bool { return true }
	s.Identity = func(*http.Request) (string, bool) { return "", false }
	for _, c := range append(changes, struct{ method, path, body string }{"GET", "/api/routines", ""}, struct{ method, path, body string }{"GET", path + "/runs", ""},
		struct{ method, path, body string }{"POST", path + "/run", `{}`}) {
		if rec := rdo(t, s, c.method, c.path, c.body); rec.Code != 403 {
			t.Errorf("%s %s without identity = %d", c.method, c.path, rec.Code)
		}
	}
	if rs, _ := s.Routines.List(); len(rs) != 1 || rs[0].Paused {
		t.Errorf("an anonymous change went through: %+v", rs)
	}
}

// The local role has no login: the Mac's own UI on 127.0.0.1 may change routines.
func TestRoutinesLocalRoleNeedsNoPasskey(t *testing.T) {
	s, priv, _, _ := routineServer(t)
	s.Cfg.Role = config.RoleLocal
	s.Identity, s.Passkey = nil, nil
	if rec := rdo(t, s, "POST", "/api/routines", reportBody(priv)); rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	if rec := rdo(t, s, "GET", "/api/routines", ""); !strings.Contains(rec.Body.String(), `"passkey_needed":false`) {
		t.Errorf("list: %s", rec.Body)
	}
}

func TestRoutineValidationAndErrors(t *testing.T) {
	s, priv, _, _ := routineServer(t)
	tests := []struct {
		name, method, path, body string
		want                     int
	}{
		{"bad json", "POST", "/api/routines", `nonsense`, 400},
		{"unknown kind", "POST", "/api/routines", strings.Replace(reportBody(priv), `"report"`, `"shell"`, 1), 400},
		{"unknown project", "POST", "/api/routines", strings.Replace(reportBody(priv), priv.ID, "nope", 1), 400},
		{"bad schedule", "POST", "/api/routines", strings.Replace(reportBody(priv), `"10:00"`, `"99:00"`, 1), 400},
		{"bad id", "PUT", "/api/routines/abc", reportBody(priv), 400},
		{"unknown routine", "PUT", "/api/routines/99", reportBody(priv), 404},
		{"unknown routine delete", "DELETE", "/api/routines/99", `{}`, 404},
		{"unknown routine run", "POST", "/api/routines/99/run", `{}`, 404},
		{"pause without a flag", "POST", "/api/routines/99/pause", `{}`, 400},
		{"cross-origin write", "POST", "/api/routines", reportBody(priv), 403},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://127.0.0.1:7420"+tc.path, strings.NewReader(tc.body))
			req.Host = "127.0.0.1:7420"
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "http://127.0.0.1:7420")
			if tc.name == "cross-origin write" {
				req.Header.Set("Origin", "https://evil.example.com")
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("%d %s, want %d", rec.Code, rec.Body, tc.want)
			}
		})
	}
	// The built-in digest cannot be deleted; its switch works.
	if err := s.Routines.SeedBuiltins(true); err != nil {
		t.Fatal(err)
	}
	rs, _ := s.Routines.List()
	d := "/api/routines/" + itoa(rs[0].ID)
	if rec := rdo(t, s, "DELETE", d, `{}`); rec.Code != 409 {
		t.Errorf("delete digest = %d", rec.Code)
	}
	if rec := rdo(t, s, "POST", d+"/pause", `{"paused":true}`); rec.Code != 200 {
		t.Errorf("pause digest = %d", rec.Code)
	}
}

// A Yonder project's routine is flagged quiet for the UI, and its changes are not named in the alert.
func TestYonderRoutineIsQuiet(t *testing.T) {
	s, _, yonder, alerts := routineServer(t)
	rec := rdo(t, s, "POST", "/api/routines", reportBody(yonder))
	if rec.Code != 201 || !strings.Contains(rec.Body.String(), `"quiet":true`) {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	time.Sleep(50 * time.Millisecond)
	if len(alerts()) != 1 || strings.Contains(alerts()[0], "Weekly research") || strings.Contains(strings.ToLower(alerts()[0]), "tools") {
		t.Errorf("alerts = %v", alerts())
	}
}

func TestRoutinesRoutesAbsentWithoutService(t *testing.T) {
	s, _ := newServer(t)
	if rec := rdo(t, s, "GET", "/api/routines", ""); rec.Code != 404 {
		t.Errorf("GET without a service = %d", rec.Code)
	}
}

type refusingRunner struct{ err error }

func (r refusingRunner) RunRoutine(context.Context, dispatch.RoutineJob) (dispatch.RoutineResult, error) {
	return dispatch.RoutineResult{}, r.err
}

// Run now says so when nothing started: 409 with the reason, not 202.
func TestRoutineRunNowWithoutASlotIs409(t *testing.T) {
	s, priv, _, _ := routineServer(t)
	s.Routines.Runner = refusingRunner{dispatch.ErrBusy}
	rec := rdo(t, s, "POST", "/api/routines", reportBody(priv))
	var created routineJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	rec = rdo(t, s, "POST", "/api/routines/"+itoa(created.ID)+"/run", `{}`)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "no free agent slot") {
		t.Fatalf("run now with no slot: %d %s", rec.Code, rec.Body)
	}
	s.Routines.Wait()
	rec = rdo(t, s, "GET", "/api/routines/"+itoa(created.ID)+"/runs", "")
	if !strings.Contains(rec.Body.String(), `"state":"skipped"`) || !strings.Contains(rec.Body.String(), "no free agent slot") {
		t.Errorf("runs = %s", rec.Body)
	}
}

// The project options say which projects have their agents held; a plan's largest size round-trips.
func TestRoutineListHeldProjectsAndMaxSize(t *testing.T) {
	s, priv, _, _ := routineServer(t)
	plan := `{"name":"Planner","kind":"plan","project_id":"` + priv.ID + `","schedule":{"kind":"daily","time":"07:00"},"size":"s","ready_target":3,"max_new":2,"max_size":"s"}`
	if rec := rdo(t, s, "POST", "/api/routines", plan); rec.Code != 201 || !strings.Contains(rec.Body.String(), `"max_size":"s"`) {
		t.Fatalf("create plan: %d %s", rec.Code, rec.Body)
	}
	held := func() bool {
		rec := rdo(t, s, "GET", "/api/routines", "")
		var list struct {
			Projects []routineProjectJSON `json:"projects"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		for _, p := range list.Projects {
			if p.ID == priv.ID {
				return p.Held
			}
		}
		t.Fatal("project missing from the options")
		return false
	}
	// Held as the dispatcher holds it: only a server-homed project the owner released is not.
	if !held() {
		t.Error("a project without a server home is reported as released")
	}
	if _, err := s.DB.Exec(`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES (?, ?, 0)`, priv.ID, satellite.HomeServer); err != nil {
		t.Fatal(err)
	}
	if held() {
		t.Error("a released server-homed project is reported as held")
	}
	if _, err := s.DB.Exec(`UPDATE project_home SET dispatch_hold = 1 WHERE project_id = ?`, priv.ID); err != nil {
		t.Fatal(err)
	}
	if !held() {
		t.Error("a server-homed project on hold is reported as held")
	}
	// Not in the server role there is no hold to report.
	s.Cfg.Role = config.RoleLocal
	rec := rdo(t, s, "GET", "/api/routines", "")
	if strings.Contains(rec.Body.String(), `"held":true`) {
		t.Errorf("a local role reported a hold: %s", rec.Body)
	}
}

// Spread previews with identity only, applies with a passkey session and exactly the previewed digest.
func TestRoutineSpreadPreviewAndApply(t *testing.T) {
	s, priv, _, alerts := routineServer(t)
	plan := `{"name":"P%d","kind":"plan","project_id":"` + priv.ID + `","schedule":{"kind":"daily","time":"08:00"},"size":"s","ready_target":3,"max_new":2}`
	for i := range 3 {
		if rec := rdo(t, s, "POST", "/api/routines", strings.Replace(plan, "%d", itoa(int64(i)), 1)); rec.Code != 201 {
			t.Fatalf("create = %d %s", rec.Code, rec.Body)
		}
	}
	rec := rdo(t, s, "GET", "/api/routines/spread", "")
	var pv routines.SpreadPlan
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &pv) != nil || len(pv.Changes) != 2 {
		t.Fatalf("preview = %d %s", rec.Code, rec.Body)
	}
	s.Passkey = func(*http.Request) bool { return false }
	if rec := rdo(t, s, "POST", "/api/routines/spread", `{"digest":"`+pv.Digest+`"}`); rec.Code != 403 {
		t.Errorf("apply without a passkey = %d", rec.Code)
	}
	s.Passkey = func(*http.Request) bool { return true }
	if rec := rdo(t, s, "POST", "/api/routines/spread", `{"digest":"other"}`); rec.Code != 409 {
		t.Errorf("apply with a stale digest = %d", rec.Code)
	}
	if rec := rdo(t, s, "POST", "/api/routines/spread", `{"digest":"`+pv.Digest+`"}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"moved":2`) {
		t.Fatalf("apply = %d %s", rec.Code, rec.Body)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		found := false
		for _, a := range alerts() {
			found = found || strings.Contains(a, "re-timed")
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no re-timed alert: %v", alerts())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A Run now that fails before the dispatcher admits it says so instead of answering 202.
func TestRoutineRunNowFailedBeforeAdmissionIsAnError(t *testing.T) {
	s, priv, _, _ := routineServer(t)
	s.Routines.Runner = refusingRunner{errors.New("worktree: no space left")}
	rec := rdo(t, s, "POST", "/api/routines", reportBody(priv))
	var created routineJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	rec = rdo(t, s, "POST", "/api/routines/"+itoa(created.ID)+"/run", `{}`)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "worktree: no space left") {
		t.Fatalf("run now: %d %s", rec.Code, rec.Body)
	}
	s.Routines.Wait()
}
