package web

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"baton/internal/agents"
	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/gate"
	"baton/internal/projects"
	"baton/internal/usage"
)

type currentJSON struct {
	ID       string  `json:"id"`
	Title    string  `json:"title"`
	Progress float64 `json:"progress"`
}

type summaryJSON struct {
	ID           string       `json:"id"`
	Name         string       `json:"name"`
	Profile      string       `json:"profile"`
	Stack        []string     `json:"stack"`
	Status       string       `json:"status"`
	Current      *currentJSON `json:"current"`
	LastActivity *string      `json:"last_activity"`
	Tool         *string      `json:"tool"`
	Decisions    int          `json:"decisions"`
	// Home is local, server or mac (server and satellite roles only).
	Home string `json:"home,omitempty"`
	// Work marks a project of the work profile (config work_profile_name).
	Work bool `json:"work,omitempty"`
	// Satellite projects (server role): the device name, whether only
	// totals are known (a work project with uploads off), whether the device
	// is online, and the newest day totals.
	Where      string      `json:"where,omitempty"`
	TotalsOnly bool        `json:"totals_only,omitempty"`
	Online     *bool       `json:"online,omitempty"`
	Totals     *totalsJSON `json:"totals,omitempty"`
}

// overviewProjectJSON is a project card on the overview: the summary plus
// its live (not ended) agent sessions, in GET /api/agents order.
type overviewProjectJSON struct {
	summaryJSON
	Agents []projectAgentJSON `json:"agents"`
}

type projectDetailJSON struct {
	summaryJSON
	Path    string `json:"path"`
	Tracked bool   `json:"tracked"`
}

const liveWindow = 10 * time.Minute

// lastSession returns the tool and end time of a project's latest session.
func (s *Server) lastSession(id string) (string, time.Time) {
	var tool string
	var ended int64
	err := s.DB.QueryRow(`SELECT tool, ended FROM sessions WHERE project_id = ? ORDER BY ended DESC LIMIT 1`, id).Scan(&tool, &ended)
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return "", time.Time{}
	}
	return tool, time.Unix(ended, 0)
}

func (s *Server) lastEvent(id string) (time.Time, string, string) {
	var ts int64
	var kind, text string
	if err := s.DB.QueryRow(`SELECT ts, kind, text FROM events WHERE project_id = ? ORDER BY ts DESC, id DESC LIMIT 1`, id).Scan(&ts, &kind, &text); err != nil {
		return time.Time{}, "", ""
	}
	return time.Unix(ts, 0), kind, text
}

func (s *Server) lastGateFailed(id string) bool {
	var text string
	if err := s.DB.QueryRow(`SELECT text FROM events WHERE project_id = ? AND kind = 'gate' ORDER BY ts DESC, id DESC LIMIT 1`, id).Scan(&text); err != nil {
		return false
	}
	return strings.HasSuffix(text, "failed")
}

// progress reads "- [x]" / "- [ ]" checklist lines from an item body.
func progress(it backlog.Item) float64 {
	done, total := 0, 0
	for _, l := range it.Body {
		t := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(t, "- [x]") || strings.HasPrefix(t, "- [X]"):
			done++
			total++
		case strings.HasPrefix(t, "- [ ]"):
			total++
		}
	}
	if total == 0 {
		return 0.5
	}
	return float64(done) / float64(total)
}

func (s *Server) summaries(ps []projects.Project, now time.Time) []summaryJSON {
	out := make([]summaryJSON, 0, len(ps))
	for _, p := range ps {
		sum, _ := s.summarize(p, now)
		sum.Stack = nonNil(gate.Detect(p.Path)) // runs git: kept out of summarize, the Projects list does not need it
		out = append(out, sum)
	}
	return out
}

// summarize is a project card of a server-tracked project, with its item
// counts by status word (nil when the backlog cannot be read). Stack is left
// empty: detecting it spawns git, so summaries() fills it.
func (s *Server) summarize(p projects.Project, now time.Time) (summaryJSON, map[string]int) {
	sum := summaryJSON{ID: p.ID, Name: p.Name, Profile: p.Profile, Work: s.Cfg.IsWork(p.Profile), Stack: []string{}, Status: "idle", Home: s.homeOf(p.ID)}
	tool, ended := s.lastSession(p.ID)
	evTS, _, _ := s.lastEvent(p.ID)
	last := ended
	if evTS.After(last) {
		last = evTS
	}
	sum.LastActivity = rfc(last)
	sum.Tool = strPtr(tool)
	doc, err := backlog.OpenStore(p.Path).Load()
	inReview := false
	var counts map[string]int
	if err == nil {
		counts = map[string]int{}
		for _, it := range doc.Items() {
			counts[statusWord[it.Status]]++
			switch {
			case it.Status == backlog.NeedsDecision && it.Kind == backlog.KindDecision:
				sum.Decisions++
			case it.Status == backlog.InProgress && sum.Current == nil:
				sum.Current = &currentJSON{ID: it.ID, Title: it.Title, Progress: progress(*it)}
			case it.Status == backlog.InReview:
				inReview = true
			}
		}
	}
	switch {
	case !ended.IsZero() && now.Sub(ended) <= liveWindow:
		sum.Status = "working"
	case inReview || s.lastGateFailed(p.ID):
		sum.Status = "review"
	}
	return sum, counts
}

func (s *Server) countEvents(from, to time.Time, match func(kind, text string) bool) int {
	rows, err := s.DB.Query(`SELECT kind, text FROM events WHERE ts >= ? AND ts < ?`, from.Unix(), to.Unix())
	if err != nil {
		return 0
	}
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		var k, t string
		if rows.Scan(&k, &t) == nil && match(k, t) {
			n++
		}
	}
	return n
}

func isDone(kind, text string) bool {
	return kind == "decision" || (kind == "item_moved" && strings.HasSuffix(text, "-> Done"))
}

func (s *Server) costBetween(from, to time.Time) float64 {
	rows, err := usage.SummarizeWith(s.DB, from, "tool", s.Prices)
	if err != nil {
		return 0
	}
	total := 0.0
	for _, r := range rows {
		total += r.USD
	}
	if !to.IsZero() {
		later, err := usage.SummarizeWith(s.DB, to, "tool", s.Prices)
		if err == nil {
			for _, r := range later {
				total -= r.USD
			}
		}
	}
	return total
}

func (s *Server) overview(w http.ResponseWriter, _ *http.Request) {
	now := s.now()
	week, prev := now.AddDate(0, 0, -7), now.AddDate(0, 0, -14)
	tracked, err := s.tracked()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	all := s.summaries(tracked, now)
	for _, mp := range s.macProjects() {
		all = append(all, s.macSummary(mp))
	}
	sessions, err := s.sessions(now)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	byProject := map[string][]projectAgentJSON{}
	busy := map[string]bool{}
	waitingForYou, approvals := 0, 0
	for _, a := range sessions {
		if waitsForOwner(a) {
			if a.State == agents.StateApproval {
				approvals++
			} else {
				waitingForYou++
			}
		}
		if a.ProjectID == "" || a.State == agents.StateEnded {
			continue
		}
		byProject[a.ProjectID] = append(byProject[a.ProjectID], projectAgentJSON{Tool: a.Tool, State: a.State, Model: a.Model})
		if a.State == agents.StateWorking || a.State == agents.StateApproval {
			busy[a.ProjectID] = true
		}
	}
	var active []overviewProjectJSON
	waiting := 0
	for _, sm := range all {
		waiting += sm.Decisions
		if busy[sm.ID] {
			sm.Status = "working"
		}
		ag := byProject[sm.ID]
		if ag == nil {
			ag = []projectAgentJSON{}
		}
		recent := false
		if sm.LastActivity != nil {
			if t, err := time.Parse(time.RFC3339, *sm.LastActivity); err == nil && now.Sub(t) <= 7*24*time.Hour {
				recent = true
			}
		}
		if recent || len(byProject[sm.ID]) > 0 {
			active = append(active, overviewProjectJSON{summaryJSON: sm, Agents: ag})
		}
	}
	sort.SliceStable(active, func(i, j int) bool { return deref(active[i].LastActivity) > deref(active[j].LastActivity) })
	doneWeek := s.countEvents(week, now.Add(time.Second), isDone)
	donePrev := s.countEvents(prev, week, isDone)
	costWeek := s.costBetween(week, time.Time{})
	costPrev := s.costBetween(prev, week)
	var perDone, passRate *float64
	if doneWeek > 0 {
		v := costWeek / float64(doneWeek)
		perDone = &v
	}
	gates := s.countEvents(week, now.Add(time.Second), func(k, _ string) bool { return k == "gate" })
	if gates > 0 {
		passed := s.countEvents(week, now.Add(time.Second), func(k, t string) bool { return k == "gate" && strings.HasSuffix(t, "passed") })
		v := float64(passed) / float64(gates)
		passRate = &v
	}
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	var live int
	_ = s.DB.QueryRow(`SELECT count(*) FROM sessions WHERE ended >= ?`, now.Add(-liveWindow).Unix()).Scan(&live)
	if active == nil {
		active = []overviewProjectJSON{}
	}
	writeJSON(w, map[string]any{
		"pulse": map[string]any{"done_week": doneWeek, "done_prev": donePrev, "cost_week": costWeek, "cost_prev": costPrev,
			"cost_per_done": perDone, "gate_pass_rate": passRate},
		"center": map[string]any{"done_today": s.countEvents(today, now.Add(time.Second), isDone), "live_sessions": live, "decisions_waiting": waiting,
			"waiting_for_you": waitingForYou, "approvals": approvals},
		"projects": active,
		"quiet":    len(all) - len(active),
	})
}

func sinceParam(r *http.Request, def string, now time.Time) (time.Time, string, error) {
	v := r.URL.Query().Get("since")
	if v == "" {
		v = def
	}
	if n, err := strconv.Atoi(strings.TrimSuffix(v, "d")); err == nil && strings.HasSuffix(v, "d") && n > 0 && n <= 3650 {
		return now.AddDate(0, 0, -n), v, nil
	}
	return time.Time{}, v, fmt.Errorf("bad since %q (use e.g. 7d)", v)
}

func family(model string) string {
	for _, f := range []string{"opus", "sonnet", "haiku", "fable", "gpt"} {
		if strings.Contains(model, f) {
			return f
		}
	}
	return "other"
}

func (s *Server) families(since time.Time) map[string]map[string]float64 {
	out := map[string]map[string]float64{}
	rows, err := s.DB.Query(`SELECT project_id, model, sum(input), sum(output), sum(cache_write5m), sum(cache_write1h), sum(cache_read)
		FROM usage WHERE ts >= ? GROUP BY project_id, model`, since.Unix())
	if err != nil {
		return out
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var r usage.Record
		var pid string
		if rows.Scan(&pid, &r.Model, &r.Input, &r.Output, &r.CacheWrite5m, &r.CacheWrite1h, &r.CacheRead) != nil {
			continue
		}
		usd, _ := usage.Cost(r, s.Prices)
		if out[pid] == nil {
			out[pid] = map[string]float64{}
		}
		out[pid][family(r.Model)] += usd
	}
	return out
}

func (s *Server) cost(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	since, label, err := sinceParam(r, "7d", now)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	by := r.URL.Query().Get("by")
	if by == "" {
		by = "project"
	}
	if by != "project" && by != "model" && by != "tool" {
		writeErr(w, http.StatusBadRequest, errors.New("by must be project, model or tool"))
		return
	}
	rows, err := usage.SummarizeWith(s.DB, since, by, s.Prices)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	names := s.projectNames()
	var fams map[string]map[string]float64
	if by == "project" {
		fams = s.families(since)
	}
	out := make([]map[string]any, 0, len(rows))
	total := 0.0
	for _, row := range rows {
		total += row.USD
		key := row.Key
		m := map[string]any{"input": row.Input, "output": row.Output, "cache_write": row.CacheWrite, "cache_read": row.CacheRead,
			"usd": row.USD, "unpriced": row.Unpriced, "sessions": row.Sessions}
		if by == "project" {
			pid := key
			if pid == usage.Unassigned {
				pid = ""
			}
			if n, ok := names[pid]; ok {
				key = n
			} else if pid == "" {
				key = usage.Unassigned
			}
			fl := []map[string]any{}
			for f, v := range fams[pid] {
				fl = append(fl, map[string]any{"family": f, "usd": v})
			}
			sort.Slice(fl, func(i, j int) bool { return fl[i]["usd"].(float64) > fl[j]["usd"].(float64) })
			m["families"] = fl
		}
		m["key"] = key
		out = append(out, m)
	}
	writeJSON(w, map[string]any{"since": label, "by": by, "total_usd": total, "rows": out})
}

func causes(sc usage.SessionCost) []string {
	var c []string
	if sc.AvgContext > 150_000 {
		c = append(c, fmt.Sprintf("large context (avg %dk tokens per turn)", sc.AvgContext/1000))
	}
	if sc.MaxContext > 500_000 {
		c = append(c, fmt.Sprintf("context peaked at %dk", sc.MaxContext/1000))
	}
	if sc.Turns > 1000 {
		c = append(c, fmt.Sprintf("very long session (%d turns)", sc.Turns))
	}
	if strings.Contains(sc.Model, "opus") && sc.Turns < 40 {
		c = append(c, "opus for a short session")
	}
	if c == nil {
		c = []string{}
	}
	return c
}

func (s *Server) topSessions(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	since, _, err := sinceParam(r, "7d", now)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	if n <= 0 || n > 50 {
		n = 10
	}
	top, err := usage.TopSessionsWith(s.DB, since, n, s.Prices)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	names := s.projectNames()
	devs := s.deviceNames()
	out := make([]map[string]any, 0, len(top))
	for _, sc := range top {
		var started, ended int64
		_ = s.DB.QueryRow(`SELECT started, ended FROM sessions WHERE tool = ? AND session = ?`, sc.Tool, sc.Session).Scan(&started, &ended)
		var in, outT, cr, cw int64
		_ = s.DB.QueryRow(`SELECT coalesce(sum(input),0), coalesce(sum(output),0), coalesce(sum(cache_read),0), coalesce(sum(cache_write5m+cache_write1h),0)
			FROM usage WHERE tool = ? AND session = ? AND ts >= ?`, sc.Tool, sc.Session, since.Unix()).Scan(&in, &outT, &cr, &cw)
		pid := sc.Project
		if pid == usage.Unassigned {
			pid = ""
		}
		name := names[pid]
		if name == "" {
			name = usage.Unassigned
		}
		where := ""
		if s.Cfg.Role == config.RoleServer || s.Cfg.Role == config.RoleSatellite {
			var dev string
			_ = s.DB.QueryRow(`SELECT device FROM usage WHERE tool = ? AND session = ? LIMIT 1`, sc.Tool, sc.Session).Scan(&dev)
			where = s.whereOf(dev, devs)
		}
		out = append(out, map[string]any{
			"where": where,
			"id":    sc.Session, "project_id": pid, "project": name, "tool": sc.Tool, "model": sc.Model,
			"started": time.Unix(started, 0).UTC().Format(time.RFC3339), "duration_min": (ended - started) / 60,
			"usd": sc.USD, "input": in, "output": outT, "cache_read": cr, "cache_write": cw,
			"avg_context": sc.AvgContext, "max_context": sc.MaxContext, "causes": causes(sc),
		})
	}
	writeJSON(w, map[string]any{"sessions": out})
}

func (s *Server) timeline(w http.ResponseWriter, r *http.Request) {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days <= 0 || days > 365 {
		days = 30
	}
	now := s.now()
	y, m, d := now.Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, now.Location()).AddDate(0, 0, -(days - 1))
	names := s.projectNames()
	type day struct {
		Date      string           `json:"date"`
		Done      int              `json:"done"`
		Decisions int              `json:"decisions"`
		USD       float64          `json:"usd"`
		Items     []map[string]any `json:"items"`
		// Runs (server and satellite roles) are the agent runs started that
		// day, with where each ran.
		Runs []map[string]any `json:"runs,omitempty"`
	}
	byDate := map[string]*day{}
	list := make([]*day, 0, days)
	for i := 0; i < days; i++ {
		k := start.AddDate(0, 0, i).Format("2006-01-02")
		dd := &day{Date: k, Items: []map[string]any{}}
		byDate[k] = dd
		list = append(list, dd)
	}
	evs, _ := events.List(s.DB, start, 0)
	for _, e := range evs {
		dd := byDate[e.TS.In(now.Location()).Format("2006-01-02")]
		if dd == nil || !isDone(e.Kind, e.Text) {
			continue
		}
		id, rest, _ := strings.Cut(e.Text, " ")
		title := strings.TrimSuffix(rest, " -> Done")
		kind := "task"
		if strings.HasPrefix(id, "D-") {
			kind = "decision"
		}
		if e.Kind == "decision" {
			dd.Decisions++
			title, _, _ = strings.Cut(rest, ":")
		} else {
			dd.Done++
		}
		dd.Items = append(dd.Items, map[string]any{"project_id": e.ProjectID, "project": names[e.ProjectID], "id": id, "kind": kind, "title": title})
	}
	if where := s.roleWhere(); where != "" {
		addRun := func(started time.Time, m map[string]any) {
			if dd := byDate[started.In(now.Location()).Format("2006-01-02")]; dd != nil {
				dd.Runs = append(dd.Runs, m)
			}
		}
		if runs, err := dispatch.ListRuns(s.DB); err == nil {
			for _, r := range runs {
				addRun(r.Started, map[string]any{"project_id": r.ProjectID, "project": names[r.ProjectID], "item_id": r.ItemID,
					"tool": r.Tool, "state": r.State, "usd": r.USD, "where": where, "retry_of": r.RetryOf})
			}
		}
		for _, mp := range s.macProjects() {
			for _, r := range mp.Runs {
				addRun(time.Unix(r.Started, 0), map[string]any{"project_id": mp.ID, "project": mp.Name, "item_id": r.ItemID,
					"tool": r.Tool, "state": r.State, "usd": r.USD, "where": mp.DeviceName})
			}
		}
	}
	if rows, err := usage.SummarizeWith(s.DB, start, "day", s.Prices); err == nil {
		for _, row := range rows {
			if dd := byDate[row.Key]; dd != nil {
				dd.USD = row.USD
			}
		}
	}
	writeJSON(w, map[string]any{"days": list})
}

// uiKind maps stored event kinds to the UI's activity kinds.
func uiKind(e events.Event) string {
	switch e.Kind {
	case "session":
		return "session_start"
	case "decision":
		return "decision_answered"
	case "gate":
		if strings.HasSuffix(e.Text, "failed") {
			return "gate_fail"
		}
		return "gate_pass"
	case "item_added":
		if strings.HasPrefix(e.Text, "D-") {
			return "decision_proposed"
		}
		return "item_added"
	case "item_moved", "item_comment", "retro", "brain", "agent_state", "run_started", "run_review", "run_failed", "merged":
		return e.Kind
	}
	return "backlog"
}

func (s *Server) eventJSON(e events.Event, names map[string]string) map[string]any {
	return map[string]any{"id": e.ID, "ts": e.TS.UTC().Format(time.RFC3339), "kind": uiKind(e),
		"project_id": e.ProjectID, "project": names[e.ProjectID], "text": e.Text}
}

func (s *Server) activity(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	evs, err := events.List(s.DB, time.Time{}, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	names := s.projectNames()
	out := make([]map[string]any, 0, len(evs))
	for _, e := range evs {
		out = append(out, s.eventJSON(e, names))
	}
	writeJSON(w, map[string]any{"events": out})
}

// SSE timing; variables so tests can shorten them.
var (
	ssePoll      = time.Second
	sseHeartbeat = 20 * time.Second
)

// sseBatch bounds one tail query; a backlog is drained in several batches.
const sseBatch = 500

// events streams the events table over SSE. It tails the table by id, so
// events recorded by other processes (baton mcp, the CLI, hooks, jobs) arrive
// within ssePoll; in-process events wake it immediately. Every event carries
// "id: <n>" so EventSource resumes via Last-Event-ID without gaps or repeats.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, errors.New("streaming unsupported"))
		return
	}
	wake, cancel := events.Subscribe()
	defer cancel()
	last, err := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64)
	if err != nil || last < 0 {
		if last, err = events.MaxID(s.DB); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	// The stream lives as long as the page: the server's write timeout does not apply to it.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	if _, err := fmt.Fprint(w, ": connected\n\n"); err != nil {
		return
	}
	fl.Flush()
	poll := time.NewTicker(ssePoll)
	defer poll.Stop()
	beat := time.NewTicker(sseHeartbeat)
	defer beat.Stop()
	names := s.projectNames()
	// drain sends every event after last; false means the client is gone.
	drain := func() bool {
		for {
			evs, err := events.After(s.DB, last, sseBatch)
			if err != nil {
				return true // transient (e.g. busy database): retry on the next tick
			}
			for _, e := range evs {
				if _, known := names[e.ProjectID]; !known && e.ProjectID != "" {
					names = s.projectNames()
				}
				b, _ := json.Marshal(s.eventJSON(e, names))
				if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.ID, uiKind(e), b); err != nil {
					return false
				}
				last = e.ID
			}
			if len(evs) > 0 {
				fl.Flush()
			}
			if len(evs) < sseBatch {
				return true
			}
		}
	}
	if !drain() {
		return
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-beat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			fl.Flush()
			continue
		case _, ok := <-wake:
			if !ok {
				wake = nil // never fires again; polling continues
			}
		case <-poll.C:
		}
		if !drain() {
			return
		}
	}
}
