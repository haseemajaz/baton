package web

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"sort"
	"strings"

	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/projects"
	"baton/internal/satellite"
	"baton/internal/usage"
)

// GET /api/projects lists every project Baton knows, whatever its activity:
// the tracked ones of this machine and, in the server role, every project a
// satellite reports (a work project with uploads off only as its
// pseudonym with totals). The UI groups them by workspace and folder. This
// machine's untracked and ignored projects are listed apart (not_in_baton).

// Workspaces are implied by the project profile: projects of the work profile
// (config work_profile_name) are "work", everything else "private".
const (
	workspacePrivate = "private"
	workspaceWork    = "work"
)

type dayCostJSON struct {
	Day string  `json:"day"`
	USD float64 `json:"usd"`
}

// projectRowJSON is one row of the Projects view.
type projectRowJSON struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Profile   string `json:"profile"`
	Workspace string `json:"workspace"`
	// Folder is the first path segment of a name like "side-projects/timetable"
	// ("" for a project directly in the workspace).
	Folder string `json:"folder"`
	// Home is server, mac or local ("" in the local role); Where names the
	// satellite device of a Mac project.
	Home       string `json:"home,omitempty"`
	Where      string `json:"where,omitempty"`
	Online     *bool  `json:"online,omitempty"`
	TotalsOnly bool   `json:"totals_only"`
	Status     string `json:"status"`
	Decisions  int    `json:"decisions"`
	// Counts are the item counts by status word (empty when unknown).
	Counts map[string]int `json:"counts"`
	// CostWeek is the project's cost over the last 7 days (this machine's
	// usage); null for a satellite project, whose cost is only known as the
	// newest day's totals (CostDay).
	CostWeek     *float64     `json:"cost_week_usd"`
	CostDay      *dayCostJSON `json:"cost_day"`
	LastActivity *string      `json:"last_activity"`
	BrainNote    *string      `json:"brain_note"`
	// Placement says where the project's data lives in plain terms (placeMac,
	// placeServer, placeDetails, placeTotals).
	Placement string `json:"placement"`
	// HomeActions: the same switches the project detail offers (server and
	// satellite roles, projects of this machine). Absent where the project
	// is only listed (a Mac project seen from the server, or the local role),
	// so the Projects view offers no control there.
	HomeActions *homeActionsJSON `json:"home_actions,omitempty"`
	// DispatchHold (server role, a project homed on the server): its agents are held until the owner
	// allows them. Absent elsewhere, so the Projects view offers no hold control there.
	DispatchHold *bool `json:"dispatch_hold,omitempty"`
	// Breaker is why the dispatcher skips this project for now (3 failures in a row, T-56); omitted
	// when it does not.
	Breaker string `json:"breaker,omitempty"`
	// AgentWeb: the project's unattended runs may use WebFetch and WebSearch (server role, a project
	// homed on the server; default off). Absent elsewhere.
	AgentWeb *bool `json:"agent_web,omitempty"`
}

// Placements of a project: a private project is on the Mac only until it is
// homed on the server; a work project always stays on the Mac and either
// copies its details (items without paths or code, runs, gates) or only its
// totals to the server.
const (
	placeMac     = "mac"
	placeServer  = "server"
	placeDetails = "details"
	placeTotals  = "totals"
)

// placementOf names where a project lives. upload is the work upload
// switch (a Mac project seen from the server uploads unless it is totals-only).
// Without a server (the local role) nothing is copied anywhere: every project
// is on the Mac only.
func placementOf(role string, work bool, home string, totalsOnly, upload bool) string {
	if role != config.RoleServer && role != config.RoleSatellite {
		return placeMac
	}
	if work {
		if totalsOnly || !upload {
			return placeTotals
		}
		return placeDetails
	}
	if home == "server" {
		return placeServer
	}
	return placeMac
}

func workspaceOf(work bool) string {
	if work {
		return workspaceWork
	}
	return workspacePrivate
}

// folderOf is the first path segment of a project name ("" without a "/").
func folderOf(name string) string {
	if i := strings.Index(name, "/"); i > 0 {
		return name[:i]
	}
	return ""
}

func rowOf(sum summaryJSON, counts map[string]int) projectRowJSON {
	if counts == nil {
		counts = map[string]int{}
	}
	return projectRowJSON{ID: sum.ID, Name: sum.Name, Profile: sum.Profile, Workspace: workspaceOf(sum.Work), Folder: folderOf(sum.Name),
		Home: sum.Home, Where: sum.Where, Online: sum.Online, TotalsOnly: sum.TotalsOnly, Status: sum.Status, Decisions: sum.Decisions,
		Counts: counts, LastActivity: sum.LastActivity}
}

// withPlacement sets the row's placement from its summary and the upload switch.
func (r projectRowJSON) withPlacement(sum summaryJSON, upload bool, role string) projectRowJSON {
	r.Placement = placementOf(role, sum.Work, sum.Home, sum.TotalsOnly, upload)
	return r
}

// macCounts are a satellite project's item counts by status word: its
// items, or the newest day's totals when only totals are known.
func macCounts(p satellite.MacProject) map[string]int {
	counts := map[string]int{}
	for _, ip := range p.Items {
		if _, word, ok := statusOfTitle(ip.Status); ok {
			counts[word]++
		}
	}
	if len(p.Items) == 0 && p.Totals != nil {
		for title, n := range p.Totals.Counts {
			if _, word, ok := statusOfTitle(title); ok {
				counts[word] += n
			}
		}
	}
	return counts
}

// Track states of a project Baton found but does not track.
const (
	stateUntracked = "untracked"
	stateIgnored   = "ignored"
)

// notInBatonJSON is one row of the Projects view's "Not in Baton" group: a
// project a scan of this machine found that is not tracked. Name only, no path.
type notInBatonJSON struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Workspace string `json:"workspace"`
	State     string `json:"state"`
}

// notInBaton lists this machine's untracked and ignored projects whose folder
// still exists (the Macs report only tracked ones). The server role never
// names a work project here: work projects stay on the Mac.
func (s *Server) notInBaton() ([]notInBatonJSON, error) {
	all, err := projects.List(s.DB, projects.Filter{})
	if err != nil {
		return nil, err
	}
	out := []notInBatonJSON{}
	for _, p := range all {
		work := s.Cfg.IsWork(p.Profile)
		if p.Track == projects.TrackTracked || (work && s.Cfg.Role == config.RoleServer) {
			continue
		}
		if _, err := os.Stat(p.Path); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		state := stateUntracked
		if p.Track == projects.TrackIgnored {
			state = stateIgnored
		}
		out = append(out, notInBatonJSON{ID: p.ID, Name: p.Name, Workspace: workspaceOf(work), State: state})
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

// projectList is GET /api/projects.
func (s *Server) projectList(w http.ResponseWriter, _ *http.Request) {
	now := s.now()
	tracked, err := s.tracked()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	week := map[string]float64{}
	if rows, err := usage.SummarizeWith(s.DB, now.AddDate(0, 0, -7), "project", s.Prices); err != nil {
		s.warn("project cost", err)
	} else {
		for _, r := range rows {
			week[r.Key] = r.USD
		}
	}
	out := make([]projectRowJSON, 0, len(tracked))
	for _, p := range tracked {
		sum, counts := s.summarize(p, now)
		h, err := satellite.GetHome(s.DB, p.ID)
		if err != nil {
			s.warn("project home", err)
		}
		row := rowOf(sum, counts).withPlacement(sum, h.Upload, s.Cfg.Role)
		if s.Cfg.Role == config.RoleServer || s.Cfg.Role == config.RoleSatellite {
			ha := s.homeActionsOf(p, h)
			row.HomeActions = &ha
		}
		if s.Cfg.Role == config.RoleServer && h.Home == satellite.HomeServer {
			held := h.DispatchHold
			row.DispatchHold = &held
		}
		if usd, ok := week[p.ID]; ok {
			row.CostWeek = &usd
		}
		if s.Dispatcher != nil {
			row.Breaker = s.Dispatcher.ProjectBreaker(p.ID)
		}
		if s.Cfg.Role == config.RoleServer && h.Home == satellite.HomeServer {
			web := dispatch.AgentWebAllowed(s.DB, p.ID)
			row.AgentWeb = &web
		}
		if p.BrainNote != "" {
			row.BrainNote = strPtr(p.BrainNote)
		}
		out = append(out, row)
	}
	for _, mp := range s.macProjects() {
		sum := s.macSummary(mp)
		row := rowOf(sum, macCounts(mp)).withPlacement(sum, !mp.TotalsOnly, s.Cfg.Role)
		ha := s.macHomeActions(mp)
		row.HomeActions = &ha
		if mp.Totals != nil {
			row.CostDay = &dayCostJSON{Day: mp.Totals.Day, USD: mp.Totals.USD}
		}
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Workspace != b.Workspace {
			return a.Workspace < b.Workspace
		}
		if a.Folder != b.Folder {
			return a.Folder < b.Folder
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	others, err := s.notInBaton()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// mac_unknown: this is the server, which cannot know what the Macs have not tracked.
	writeJSON(w, map[string]any{"projects": out, "not_in_baton": others, "mac_unknown": s.Cfg.Role == config.RoleServer})
}
