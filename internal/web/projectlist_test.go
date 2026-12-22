package web

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/satellite"
)

type listedProject struct {
	ID           string           `json:"id"`
	Name         string           `json:"name"`
	Profile      string           `json:"profile"`
	Workspace    string           `json:"workspace"`
	Folder       string           `json:"folder"`
	Home         string           `json:"home"`
	Where        string           `json:"where"`
	TotalsOnly   bool             `json:"totals_only"`
	Counts       map[string]int   `json:"counts"`
	CostWeek     *float64         `json:"cost_week_usd"`
	CostDay      *dayCostJSON     `json:"cost_day"`
	LastActivity *string          `json:"last_activity"`
	BrainNote    *string          `json:"brain_note"`
	Placement    string           `json:"placement"`
	HomeActions  *homeActionsJSON `json:"home_actions"`
}

func listProjects(t *testing.T, s *Server) map[string]listedProject {
	t.Helper()
	rec := do(t, s.Handler(), "GET", "/api/projects", "")
	if rec.Code != 200 {
		t.Fatalf("GET /api/projects: %d %s", rec.Code, rec.Body)
	}
	var v struct {
		Projects []listedProject `json:"projects"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	out := map[string]listedProject{}
	for _, p := range v.Projects {
		out[p.Name] = p
	}
	if len(out) != len(v.Projects) {
		t.Fatalf("duplicate names in %s", rec.Body)
	}
	return out
}

// addNested tracks a project in a nested folder of the workspace.
func addNested(t *testing.T, s *Server, rel, profile, note string) projects.Project {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ws", filepath.FromSlash(rel))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := projects.Project{ID: projects.ID(dir), Path: dir, Name: rel, Profile: profile, Track: projects.TrackTracked, BrainNote: note}
	if _, err := projects.Sync(s.DB, []projects.Project{p}); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetTrack(s.DB, p.ID, projects.TrackTracked); err != nil {
		t.Fatal(err)
	}
	if note != "" {
		if err := projects.SetBrainNote(s.DB, p.ID, note); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

// TestProjectListLocalRole: every tracked project is listed (also a quiet
// one the overview hides), with workspace, folder, counts, 7-day cost and
// brain note; no home, no device.
func TestProjectListLocalRole(t *testing.T) {
	s, alpha := newServer(t)
	now := fixedNow(s, time.Now())
	quiet := addNested(t, s, "side-projects/timetable", "private", "02_Projects/Timetable.md")
	if _, err := actions.Add(actions.Deps{DB: s.DB}, quiet, backlog.Item{Title: "Ship it", Status: backlog.Ready}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO usage (tool, session, msg_key, project_id, model, ts, input, output) VALUES ('claude','s1','k1',?,'claude-opus-5-5',?,1000000,100000)`,
		quiet.ID, now.Add(-24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO usage (tool, session, msg_key, project_id, model, ts, input, output) VALUES ('claude','s2','k2',?,'claude-opus-5-5',?,1000000,100000)`,
		quiet.ID, now.Add(-30*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	got := listProjects(t, s)
	if len(got) != 2 {
		t.Fatalf("want 2 projects, got %v", got)
	}
	a := got[alpha.Name]
	if a.Workspace != "work" || a.Folder != "" || a.Home != "" || a.Where != "" || a.TotalsOnly {
		t.Fatalf("alpha = %+v", a)
	}
	if a.Counts["needs_decision"] != 1 || a.Counts["in_progress"] != 1 || a.BrainNote == nil || *a.BrainNote != "02_Projects/Alpha.md" {
		t.Fatalf("alpha counts/brain = %+v", a)
	}
	q := got["side-projects/timetable"]
	if q.Workspace != "private" || q.Folder != "side-projects" || q.Counts["ready"] != 1 || q.BrainNote == nil || *q.BrainNote != "02_Projects/Timetable.md" {
		t.Fatalf("quiet = %+v", q)
	}
	if q.CostWeek == nil || *q.CostWeek <= 0 {
		t.Fatalf("7-day cost missing: %+v", q)
	}
	// Opus 5.5 at 1M input ($4) + 100k output ($2) is one row; the 30-day-old twin must not count.
	if *q.CostWeek < 5.99 || *q.CostWeek > 6.01 {
		t.Fatalf("cost counts old usage: %v", *q.CostWeek)
	}
	if a.CostWeek != nil {
		t.Fatalf("alpha has no usage: %v", *a.CostWeek)
	}
	// Without a server everything is on the Mac only; the switches are not offered (as in the detail).
	if a.Placement != placeMac || q.Placement != placeMac || a.HomeActions != nil || q.HomeActions != nil {
		t.Fatalf("local placement: alpha %q %+v, quiet %q %+v", a.Placement, a.HomeActions, q.Placement, q.HomeActions)
	}
}

// TestProjectListPlacementSatellite: on the Mac, a private project can move,
// a Yonder project offers the upload switch and shows what it copies, and a
// moved project says it is on the server and offers no move.
func TestProjectListPlacementSatellite(t *testing.T) {
	s, alpha, beta, _, _ := homeEnv(t)
	got := listProjects(t, s)
	a, b := got[alpha.Name], got[beta.Name]
	if a.Placement != placeTotals || a.HomeActions == nil || !a.HomeActions.CanSetUpload || a.HomeActions.Upload || a.HomeActions.CanMove || !a.HomeActions.WorkProfile {
		t.Fatalf("alpha = %q %+v", a.Placement, a.HomeActions)
	}
	if b.Placement != placeMac || b.HomeActions == nil || !b.HomeActions.CanMove || b.HomeActions.CanSetUpload {
		t.Fatalf("beta = %q %+v", b.Placement, b.HomeActions)
	}
	// Uploads on: the details are copied.
	if rec := do(t, s.Handler(), "POST", "/api/projects/"+alpha.ID+"/home/upload", `{"on":true}`); rec.Code != 200 {
		t.Fatalf("upload on: %d %s", rec.Code, rec.Body)
	}
	if a := listProjects(t, s)[alpha.Name]; a.Placement != placeDetails || a.HomeActions == nil || !a.HomeActions.Upload {
		t.Fatalf("alpha after upload = %q %+v", a.Placement, a.HomeActions)
	}
	// Homed on the server: placement says so, the move is not offered again, and there is no way back.
	setHomeRow(t, s, beta.ID, "server", false)
	b = listProjects(t, s)[beta.Name]
	if b.Placement != placeServer || b.Home != "server" || b.HomeActions == nil || b.HomeActions.CanMove || b.HomeActions.MoveNote == "" {
		t.Fatalf("beta after move = %q %+v", b.Placement, b.HomeActions)
	}
}

// TestProjectListServerRole: server-tracked projects, a private Mac project
// in a nested folder, a Yonder project with uploads on (real name) and a
// totals-only one that stays a pseudonym.
func TestProjectListServerRole(t *testing.T) {
	e := newMacEnv(t)
	put := func(kind string, v any) {
		b, _ := json.Marshal(v)
		storeSat(t, e.s.DB, e.device, satellite.BatchItem{Kind: kind, Payload: b}, e.now)
	}
	put(satellite.KindProject, satellite.ProjectPayload{ProjectID: "odj-1", Name: "side-projects/timetable", Profile: "private", Home: "mac"})
	put(satellite.KindItem, satellite.ItemPayload{ProjectID: "odj-1", ID: "T-1", Title: "Secret private title", Status: "Done"})
	put(satellite.KindProject, satellite.ProjectPayload{ProjectID: "tp-1", Name: "mcp-servers/tracker-mcp-server", Profile: "yonder", Home: "mac", Upload: true})
	put(satellite.KindTotals, satellite.TotalsPayload{ProjectID: "tp-1", Project: "mcp-servers/tracker-mcp-server", Day: e.now.Format("2006-01-02"), USD: 1.5,
		Counts: map[string]int{"Ready": 4}})
	srv := addNested(t, e.s, "Labs_2026/labs", "private", "")
	setHomeRow(t, e.s, srv.ID, "server", false)

	got := listProjects(t, e.s)
	want := map[string][3]string{ // name -> workspace, folder, home
		"alpha":                          {"work", "", "local"},
		"Labs_2026/labs":                 {"private", "Labs_2026", "server"},
		"shop":                           {"work", "", "mac"},
		"side-projects/timetable":        {"private", "side-projects", "mac"},
		"mcp-servers/tracker-mcp-server": {"work", "mcp-servers", "mac"},
		"yonder-3":                       {"work", "", "mac"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d projects, want %d: %+v", len(got), len(want), got)
	}
	for name, w := range want {
		p, ok := got[name]
		if !ok || p.Workspace != w[0] || p.Folder != w[1] || p.Home != w[2] {
			t.Fatalf("%s = %+v (ok=%v), want %v", name, p, ok, w)
		}
	}
	if shop := got["shop"]; shop.Where != "Mac" || shop.Counts["ready"] != 1 || shop.Counts["in_review"] != 1 || shop.Counts["needs_decision"] != 1 {
		t.Fatalf("shop = %+v", shop)
	}
	if tp := got["mcp-servers/tracker-mcp-server"]; tp.Counts["ready"] != 4 || tp.CostDay == nil || tp.CostDay.USD != 1.5 || tp.TotalsOnly {
		t.Fatalf("totals-only false project = %+v", tp)
	}
	for name, want := range map[string]string{
		"alpha": placeTotals, "Labs_2026/labs": placeServer, "shop": placeDetails,
		"side-projects/timetable": placeMac, "mcp-servers/tracker-mcp-server": placeDetails, "yonder-3": placeTotals,
	} {
		if got[name].Placement != want {
			t.Errorf("%s placement = %q, want %q", name, got[name].Placement, want)
		}
	}
	// T-37: the server offers a Mac project's placement controls through satellite commands: a private
	// project can move, a Yonder project known by name can stop copying, a pseudonym offers nothing.
	if ha := got["side-projects/timetable"].HomeActions; ha == nil || !ha.CanMove || ha.CanSetUpload || ha.WorkProfile {
		t.Errorf("private Mac project home_actions = %+v", ha)
	}
	for _, name := range []string{"shop", "mcp-servers/tracker-mcp-server"} {
		if ha := got[name].HomeActions; ha == nil || ha.CanMove || !ha.CanSetUpload || !ha.Upload || !ha.WorkProfile {
			t.Errorf("%s home_actions = %+v", name, ha)
		}
	}
	if ha := got["yonder-3"].HomeActions; ha == nil || ha.CanMove || ha.CanSetUpload || !ha.WorkProfile {
		t.Errorf("pseudonym home_actions = %+v, want nothing actionable", ha)
	}
	if ha := got["Labs_2026/labs"].HomeActions; ha == nil || ha.CanMove || ha.CanSetUpload || !strings.Contains(ha.MoveNote, "start on the Mac") {
		t.Errorf("server project home_actions = %+v", ha)
	}
	n := got["yonder-3"]
	if !n.TotalsOnly || n.Counts["ready"] != 2 || n.Counts["needs_decision"] != 1 || n.CostDay == nil || n.CostDay.USD != 4.25 || n.BrainNote != nil {
		t.Fatalf("pseudonym = %+v", n)
	}
	// Nothing of a Mac project's items leaks, and a totals-only project has no titles.
	body := do(t, e.s.Handler(), "GET", "/api/projects", "").Body.String()
	for _, title := range []string{"Secret private title", "Fix checkout", "Add export", "Which carrier?"} {
		if strings.Contains(body, title) {
			t.Fatalf("item title %q in the list: %s", title, body)
		}
	}
	// The project's detail still opens for every listed Mac id.
	for _, name := range []string{"shop", "yonder-3", "side-projects/timetable"} {
		if rec := do(t, e.s.Handler(), "GET", "/api/projects/"+got[name].ID, ""); rec.Code != 200 {
			t.Fatalf("detail %s: %d", name, rec.Code)
		}
	}
}

// TestPseudonymKeepsItsNameEverywhere: a Yonder project with uploads off is
// only ever yonder-N, even when a (misbehaving or old) device sends its real
// name in a totals or project row. Neither /api/projects nor /api/overview,
// nor the project detail, may show the real name or the device's local id.
func TestPseudonymKeepsItsNameEverywhere(t *testing.T) {
	e := newMacEnv(t)
	const realName, realLocal = "Secret Yonder App", "secret-local-7"
	put := func(kind string, v any) {
		b, _ := json.Marshal(v)
		storeSat(t, e.s.DB, e.device, satellite.BatchItem{Kind: kind, Payload: b}, e.now)
	}
	put(satellite.KindTotals, satellite.TotalsPayload{ProjectID: "yonder-7", Project: realName, Day: e.now.Format("2006-01-02"), USD: 2,
		Counts: map[string]int{"Ready": 1}})
	put(satellite.KindProject, satellite.ProjectPayload{ProjectID: "yonder-7", Name: realName, Profile: "yonder", Home: "mac"})
	got := listProjects(t, e.s)
	p, ok := got["yonder-7"]
	if !ok || !p.TotalsOnly || p.Counts["ready"] != 1 {
		t.Fatalf("pseudonym row = %+v (ok=%v), rows %v", p, ok, got)
	}
	for _, path := range []string{"/api/projects", "/api/overview", "/api/projects/" + p.ID} {
		body := do(t, e.s.Handler(), "GET", path, "").Body.String()
		for _, secret := range []string{realName, realLocal} {
			if strings.Contains(body, secret) {
				t.Fatalf("%s leaks %q: %s", path, secret, body)
			}
		}
	}
}

func TestPlacementOf(t *testing.T) {
	for _, tc := range []struct {
		name                string
		role, profile, home string
		totalsOnly, upload  bool
		want                string
	}{
		{"local private", config.RoleLocal, "private", "", false, false, placeMac},
		{"local yonder with the switch on", config.RoleLocal, "yonder", "", false, true, placeMac},
		{"empty role is local", "", "yonder", "", false, false, placeMac},
		{"satellite private on the Mac", config.RoleSatellite, "private", "mac", false, false, placeMac},
		{"satellite private homed", config.RoleSatellite, "private", "server", false, false, placeServer},
		{"satellite yonder uploads off", config.RoleSatellite, "yonder", "mac", false, false, placeTotals},
		{"satellite yonder uploads on", config.RoleSatellite, "yonder", "mac", false, true, placeDetails},
		{"server sees a totals-only pseudonym", config.RoleServer, "yonder", "mac", true, false, placeTotals},
		{"server sees a Mac project with details", config.RoleServer, "yonder", "mac", false, true, placeDetails},
		{"server's own project", config.RoleServer, "private", "server", false, false, placeServer},
		{"server sees a private Mac project", config.RoleServer, "private", "mac", false, false, placeMac},
	} {
		if got := placementOf(tc.role, tc.profile == "yonder", tc.home, tc.totalsOnly, tc.upload); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The Projects view and the work flag follow the configured work profile: the owner's "yonder",
// another name, and a configuration that names none.
func TestWorkWorkspaceFollowsTheConfiguredProfile(t *testing.T) {
	for _, tc := range []struct{ name, work, restricted, profile, workspace string }{
		{"owner's yonder", "yonder", "yonder", "yonder", "work"},
		{"owner's yonder, private project", "yonder", "yonder", "private", "private"},
		{"acme", "acme", "", "acme", "work"},
		{"acme leaves yonder private", "acme", "", "yonder", "private"},
		{"no name configured, default work profile", "", "", "work", "work"},
		{"no name configured, private", "", "", "private", "private"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p := newServer(t)
			s.Cfg.WorkProfileName = tc.work
			s.Cfg.RestrictedTerms = nil
			if tc.restricted != "" {
				s.Cfg.RestrictedTerms = []string{tc.restricted}
			}
			if _, err := s.DB.Exec(`UPDATE projects SET profile = ? WHERE id = ?`, tc.profile, p.ID); err != nil {
				t.Fatal(err)
			}
			if got := listProjects(t, s)[p.Name]; got.Workspace != tc.workspace {
				t.Fatalf("workspace = %q, want %q", got.Workspace, tc.workspace)
			}
		})
	}
}
