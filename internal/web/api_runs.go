package web

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/projects"
	"baton/internal/satellite"
)

// historyRunJSON is one agent run in the run history. Device is "" for a
// run of this machine, else the satellite's name.
type historyRunJSON struct {
	Device    string  `json:"device"`
	ID        string  `json:"id"`
	ProjectID string  `json:"project_id"`
	Project   string  `json:"project"`
	ItemID    string  `json:"item_id"`
	Tool      string  `json:"tool"`
	Model     string  `json:"model"`
	Size      string  `json:"size"`
	Branch    string  `json:"branch"`
	State     string  `json:"state"`
	Gates     string  `json:"gates"`
	Reason    string  `json:"reason"`
	Summary   string  `json:"summary"`
	Started   string  `json:"started"`
	Ended     *string `json:"ended"`
	USD       float64 `json:"usd"`
	RetryOf   string  `json:"retry_of,omitempty"`
	RetriedAs string  `json:"retried_as,omitempty"`
	// Title is the item's title and BoardProject the project id the board knows it by; both empty when
	// the item is no longer in the backlog.
	Title        string `json:"title,omitempty"`
	BoardProject string `json:"board_project,omitempty"`
}

// historyTotalJSON is a day's totals of a satellite project that sends
// totals only (a work project with uploads off, under its pseudonym).
type historyTotalJSON struct {
	Device  string  `json:"device"`
	Project string  `json:"project"`
	Day     string  `json:"day"`
	USD     float64 `json:"usd"`
	Runs    int     `json:"runs"`
	RunUSD  float64 `json:"run_usd"`
}

const (
	runHistoryDefault = 200
	runHistoryMax     = 1000
	// maxRunQuery and maxRunWords bound ?q=.
	maxRunQuery = 200
	maxRunWords = 8
	// A search reads runs page by page, at most this many pages (20000 runs).
	runSearchPage  = 500
	runSearchPages = 40
)

// runHistory lists the agent runs started in ?since= (default 30d), newest
// first, at most ?limit= (default 200, max 1000): this machine's and the
// ones satellites reported, plus the satellites' day totals of projects
// that send totals only. ?q= keeps the runs that match every word in the item
// id or title, the project's name, the branch or the summary (no totals then).
func (s *Server) runHistory(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	since, label, err := sinceParam(r, "30d", now)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	limit := runHistoryDefault
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > runHistoryMax {
			writeErr(w, http.StatusBadRequest, errors.New("limit must be 1 to 1000"))
			return
		}
		limit = n
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	words := strings.Fields(strings.ToLower(q))
	if utf8.RuneCountInString(q) > maxRunQuery || len(words) > maxRunWords {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("q must be at most %d characters and %d words", maxRunQuery, maxRunWords))
		return
	}
	titles := s.itemTitles()
	names := s.projectNames()
	own, err := s.ownRuns(since, len(words) > 0, func(x dispatch.Run) bool {
		return historyRunJSON{ItemID: x.ItemID, Project: names[x.ProjectID], Branch: x.Branch, Summary: x.Summary}.titled(x.ProjectID, titles).matches(words)
	}, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	mac, err := satellite.MacRuns(s.DB, s.Cfg, since)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	totals, err := satellite.MacTotals(s.DB, s.Cfg, since)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if len(words) > 0 {
		totals = nil // a day's totals name no run
	}
	macRun := map[string]satellite.MacProject{} // by device and run id
	for _, p := range s.macProjects() {
		for _, x := range p.Runs {
			macRun[p.DeviceName+"\x00"+x.RunID] = p
		}
	}
	runs := make([]historyRunJSON, 0, len(own)+len(mac))
	for _, x := range own {
		if x.Started.Before(since) {
			continue
		}
		runs = append(runs, historyRunJSON{ID: x.ID, ProjectID: x.ProjectID, Project: names[x.ProjectID], ItemID: x.ItemID,
			Tool: x.Tool, Model: x.Model, Size: x.Size, Branch: x.Branch, State: x.State, Gates: dispatch.GateOutcome(x),
			Reason: x.Reason, Summary: x.Summary, Started: rfcOr(x.Started), Ended: rfc(x.Ended), USD: x.USD,
			RetryOf: x.RetryOf, RetriedAs: retriedAs(s, x)}.titled(x.ProjectID, titles))
	}
	for _, m := range mac {
		j := historyRunJSON{Device: m.Device, ID: m.RunID, ProjectID: m.ProjectID, Project: m.Project, ItemID: m.ItemID,
			Tool: m.Tool, Model: m.Model, Size: m.Size, Branch: m.Branch, State: m.State, Gates: m.Gates, Reason: m.Reason,
			Summary: m.Summary, Started: rfcOr(time.Unix(m.Started, 0)), USD: m.USD, RetryOf: m.RetryOf}
		if n := names[m.ProjectID]; m.ProjectID != "" && n != "" {
			j.Project = n
		}
		if m.Ended > 0 {
			j.Ended = rfc(time.Unix(m.Ended, 0))
		}
		board := m.ProjectID
		if p, ok := macRun[m.Device+"\x00"+m.RunID]; ok && board == "" {
			board, j.Project = p.ID, p.Name
		}
		if j = j.titled(board, titles); j.matches(words) {
			runs = append(runs, j)
		}
	}
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].Started > runs[j].Started })
	if len(runs) > limit {
		runs = runs[:limit]
	}
	tj := make([]historyTotalJSON, 0, len(totals))
	for _, t := range totals {
		tj = append(tj, historyTotalJSON{Device: t.Device, Project: t.Project, Day: t.Day, USD: t.USD, Runs: t.Runs, RunUSD: t.RunUSD})
	}
	writeJSON(w, map[string]any{"since": label, "runs": runs, "totals": tj})
}

// itemTitles are the titles of the items in the backlogs, by "<board project id>/<item id>". A backlog
// that cannot be read has none.
func (s *Server) itemTitles() map[string]string {
	out := map[string]string{}
	tracked := projects.TrackTracked
	list, err := projects.List(s.DB, projects.Filter{Track: &tracked})
	if err != nil {
		s.warn("run history: projects", err)
	}
	for _, p := range list {
		doc, err := backlog.OpenStore(p.Path).Load()
		if err != nil {
			continue
		}
		for _, it := range doc.Items() {
			out[p.ID+"/"+it.ID] = it.Title
		}
	}
	for _, p := range s.macProjects() {
		for _, it := range p.Items {
			out[p.ID+"/"+it.ID] = it.Title
		}
	}
	return out
}

// ownRuns lists this machine's runs since then: all of them, or the newest limit that match. The
// match is made here, not in SQL: SQLite's LIKE knows no letter case outside ASCII.
func (s *Server) ownRuns(since time.Time, search bool, match func(dispatch.Run) bool, limit int) ([]dispatch.Run, error) {
	if !search {
		return dispatch.ListRuns(s.DB)
	}
	var out []dispatch.Run
	var last *dispatch.Run
	for range runSearchPages {
		page, err := dispatch.RunPage(s.DB, since, last, runSearchPage)
		if err != nil {
			return nil, err
		}
		for _, x := range page {
			if match(x) {
				if out = append(out, x); len(out) == limit {
					return out, nil
				}
			}
		}
		if len(page) < runSearchPage {
			break
		}
		last = &page[len(page)-1]
	}
	return out, nil
}

// titled fills in the item's title when the board (under the project id board) still has the item.
func (j historyRunJSON) titled(board string, titles map[string]string) historyRunJSON {
	if t, ok := titles[board+"/"+j.ItemID]; ok {
		j.Title, j.BoardProject = t, board
	}
	return j
}

// matches reports whether every word (lower case) is in the item id or title, the project, the branch
// or the summary.
func (j historyRunJSON) matches(words []string) bool {
	hay := strings.ToLower(strings.Join([]string{j.ItemID, j.Title, j.Project, j.Branch, j.Summary}, "\n"))
	for _, w := range words {
		if !strings.Contains(hay, w) {
			return false
		}
	}
	return true
}
