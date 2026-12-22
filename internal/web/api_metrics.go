package web

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"baton/internal/metrics"
	"baton/internal/satellite"
	"baton/internal/spending"
)

// metricsJSON is GET /api/metrics. EgressOn: this Baton runs the agents' egress proxy; Truncated: the
// window held more runs than one read takes and the oldest are missing.
type metricsJSON struct {
	Days       int    `json:"days"`
	From       string `json:"from"`
	MinDecided int    `json:"min_decided"`
	Truncated  bool   `json:"truncated"`
	metrics.Report
	EgressOn bool `json:"egress_on"`
	// DeniedDays is what DeniedHosts can cover: Days, or less when events are kept shorter.
	DeniedDays  int                  `json:"denied_days"`
	DeniedHosts []metrics.DeniedHost `json:"denied_hosts"`
}

// metrics reports how well agents do over ?days= (7, 30 or 90; default 30): this machine's runs and the
// ones satellites reported. satellite.MacRuns leaves out a work project with uploads off, as in the run
// history; its day totals carry no outcomes and are not counted.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	days := 30
	if v := r.URL.Query().Get("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || !slices.Contains(metrics.Windows, n) {
			writeErr(w, http.StatusBadRequest, errors.New("days must be 7, 30 or 90"))
			return
		}
		days = n
	}
	win := metrics.NewWindow(s.now(), days, spending.Location(s.DB, s.Cfg))
	runs, truncated, err := metrics.LoadRuns(r.Context(), s.DB, win)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	names := s.projectNames()
	for i := range runs {
		runs[i].ProjectName = names[runs[i].ProjectID]
	}
	mac, err := satellite.MacRuns(s.DB, s.Cfg, win.ReadFrom())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	for _, m := range mac {
		runs = append(runs, macMetricsRun(m, names))
	}
	hosts, err := metrics.DeniedHosts(r.Context(), s.DB, win)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	deniedDays := days
	if keep := s.Cfg.Retention.EventDays; keep > 0 {
		deniedDays = min(days, keep)
	}
	writeJSON(w, metricsJSON{DeniedDays: deniedDays, Days: days, From: spending.DayOf(win.From, win.Loc), MinDecided: metrics.MinDecided, Truncated: truncated,
		Report: metrics.Compute(runs, win), EgressOn: s.EgressStats != nil, DeniedHosts: hosts})
}

// macMetricsRun is a satellite's run; a project it moved to the server is counted with the server's.
func macMetricsRun(m satellite.MacRun, names map[string]string) metrics.Run {
	r := metrics.Run{Device: m.Device, ID: m.RunID, RetryOf: m.RetryOf, ProjectID: m.ProjectID, ItemID: m.ItemID, Tool: m.Tool,
		Profile: m.Provider, Cause: m.Cause, Model: m.Model, State: m.State, Reason: m.Reason, Started: time.Unix(m.Started, 0), USD: m.USD,
		ProjectKey: m.ProjectID, ProjectName: m.Project}
	if m.Ended > 0 {
		r.Ended = time.Unix(m.Ended, 0)
	}
	if n := names[m.ProjectID]; n != "" {
		r.ProjectName = n
	}
	if m.ProjectID == "" { // the satellite's own project: known by its name only
		r.ProjectID = m.Project
		r.ProjectKey = m.Device + "/" + m.Project
		r.ProjectName = m.Project + " (" + m.Device + ")"
	}
	return r
}
