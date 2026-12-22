package web

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/planlimits"
	"baton/internal/satellite"
	"baton/internal/spending"
)

// errNotOwner refuses a settings write without the owner's browser session
// (server role).
var errNotOwner = errors.New("only the owner's browser session may change this")

// who names the person behind a write for the audit event: The owner's
// verified email in the server role (Identity), "local" elsewhere. ok is
// false in the server role without a browser identity: fail closed.
func (s *Server) who(r *http.Request) (string, bool) {
	if s.Cfg.Role != config.RoleServer {
		return "local", true
	}
	if s.Identity == nil {
		return "", false
	}
	return s.Identity(r)
}

type limitsJSON struct {
	DailyUSD        float64            `json:"daily_usd"`
	CapUSD          map[string]float64 `json:"cap_usd"`
	CodexRunsPerDay int                `json:"codex_runs_per_day"`
	MonthlyUSD      float64            `json:"monthly_usd"`
	// ProjectDailyUSD is the default daily budget of one project (0 = none); ProjectUSD overrides it
	// per project id.
	// A PUT without it keeps the config default.
	ProjectDailyUSD *float64           `json:"project_daily_usd"`
	ProjectUSD      map[string]float64 `json:"project_usd"`
}

func toLimitsJSON(l spending.Limits) limitsJSON {
	caps := map[string]float64{}
	for k, v := range l.CapUSD {
		caps[k] = v
	}
	proj := map[string]float64{}
	for k, v := range l.ProjectUSD {
		proj[k] = v
	}
	return limitsJSON{DailyUSD: l.DailyUSD, CapUSD: caps, CodexRunsPerDay: l.CodexRunsPerDay, MonthlyUSD: l.MonthlyUSD,
		ProjectDailyUSD: &l.ProjectDailyUSD, ProjectUSD: proj}
}

func (j limitsJSON) limits(def spending.Limits) spending.Limits {
	proj := def.ProjectDailyUSD
	if j.ProjectDailyUSD != nil {
		proj = *j.ProjectDailyUSD
	}
	return spending.Limits{DailyUSD: j.DailyUSD, CapUSD: j.CapUSD, CodexRunsPerDay: j.CodexRunsPerDay, MonthlyUSD: j.MonthlyUSD,
		ProjectDailyUSD: proj, ProjectUSD: j.ProjectUSD}
}

// spendingView is GET /api/settings/spending: the limits in force, the
// config defaults, where the limits come from, whether they can be edited
// here, the ranges, and the pooled spend against them.
func (s *Server) spendingView(now time.Time) (map[string]any, error) {
	lim, src := spending.Effective(s.DB, s.Cfg)
	st, err := s.dispatchState(now)
	if err != nil {
		return nil, err
	}
	editable, why := true, ""
	if s.Cfg.Role == config.RoleSatellite {
		editable, why = false, "set on the server: the budget is one pool for the VM and this Mac"
	}
	missing := []string{}
	if s.Cfg.Role == config.RoleServer {
		if m, err := satellite.MonthMissing(s.DB); err == nil {
			missing = append(missing, m...)
		} else {
			s.warn("remote month spend", err)
		}
	}
	return map[string]any{
		"effective": toLimitsJSON(lim), "defaults": toLimitsJSON(spending.Defaults(s.Cfg)), "source": src,
		"editable": editable, "readonly_reason": why,
		"ranges": map[string]any{"max_daily_usd": spending.MaxDailyUSD, "max_monthly_usd": spending.MaxMonthlyUSD,
			"max_codex_runs": spending.MaxCodexRuns, "monthly_warn_pct": spending.MonthlyWarnPct},
		"spend": map[string]any{"day_usd": st.SpentUSD, "reserved_usd": st.ReservedUSD, "codex_runs": st.CodexRuns,
			"month_usd": st.MonthSpentUSD},
		// Satellites that report no month spend (an older build): counted as $0.
		"month_missing": missing,
		"time_zone":     spending.Location(s.DB, s.Cfg).String(),
		"projects":      s.spendingProjects(now),
	}, nil
}

func (s *Server) spendingGet(w http.ResponseWriter, _ *http.Request) {
	v, err := s.spendingView(s.now())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, v)
}

// spendingPut stores the owner's override (PUT) or removes it (DELETE). The
// guard already checked the origin and content type; the server role also
// needs the owner's browser identity. Every change is an audit event with the
// old and new values.
func (s *Server) spendingPut(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Role == config.RoleSatellite {
		writeErr(w, http.StatusConflict, errors.New("spending limits are set on the server: the budget is one pool for the VM and this Mac"))
		return
	}
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	old, _ := spending.Effective(s.DB, s.Cfg)
	var cur spending.Limits
	if r.Method == http.MethodDelete {
		if err := spending.ClearOverride(s.DB); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		cur = spending.Defaults(s.Cfg)
	} else {
		var req limitsJSON
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		cur = req.limits(spending.Defaults(s.Cfg))
		if err := spending.SetOverride(s.DB, cur); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
	}
	diff := spending.Diff(old, cur)
	if diff == "" {
		diff = "no change"
	}
	text := fmt.Sprintf("spending limits %s by %s: %s", map[bool]string{true: "reset to defaults", false: "changed"}[r.Method == http.MethodDelete], who, diff)
	if err := events.Record(s.DB, "settings", "", text); err != nil {
		s.warn("audit event", err)
	}
	slog.Info("spending limits changed", "by", who, "change", diff)
	s.spendingGet(w, r)
}

type planWindowJSON struct {
	Name      string  `json:"name"`
	UsedPct   float64 `json:"used_pct"`
	WindowMin int     `json:"window_min"`
	ResetsAt  *string `json:"resets_at"`
	// Reset is true once resets_at has passed: the reading is stale.
	Reset bool `json:"reset"`
}

type planReadingJSON struct {
	Tool string `json:"tool"`
	// Source identifies the reading for Clear: "" this machine, a device id,
	// or "server" (on a satellite).
	Source  string           `json:"source"`
	LimitID string           `json:"limit_id"`
	Where   string           `json:"where"`
	Via     string           `json:"via"`
	At      string           `json:"at"`
	Windows []planWindowJSON `json:"windows"`
}

// planLimits is GET /api/plan-limits: every reading with where it came
// from, the thresholds, the current waits and what is not connected.
func (s *Server) planLimits(w http.ResponseWriter, _ *http.Request) {
	now := s.now()
	list, err := planlimits.List(s.DB)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	names := s.deviceNames()
	out := make([]planReadingJSON, 0, len(list))
	for _, r := range list {
		j := planReadingJSON{Tool: r.Tool, Source: r.Source, LimitID: r.LimitID, Where: s.whereOf(r.Source, names), Via: r.Via,
			At: rfcOr(time.Unix(r.At, 0)), Windows: []planWindowJSON{}}
		for _, win := range r.Windows {
			pw := planWindowJSON{Name: win.Name, UsedPct: win.UsedPct, WindowMin: win.WindowMin}
			if win.ResetsAt > 0 {
				t := time.Unix(win.ResetsAt, 0)
				pw.ResetsAt, pw.Reset = rfc(t), !t.After(now)
			}
			j.Windows = append(j.Windows, pw)
		}
		out = append(out, j)
	}
	waits, err := planlimits.Waits(s.DB, now)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	wj := make([]map[string]any, 0, len(waits))
	for _, wt := range waits {
		wj = append(wj, map[string]any{"tool": wt.Tool, "window": wt.Window, "used_pct": wt.UsedPct, "until": rfcOr(wt.Until),
			"where": s.whereOf(wt.Source, names), "text": wt.Text()})
	}
	notes := []string{}
	if s.Cfg.Role == config.RoleServer {
		notes = append(notes, "VM Claude runs use claude -p, which has no status line: Claude readings come from the Mac.")
	}
	writeJSON(w, map[string]any{"readings": out, "waits": wj, "warn_pct": planlimits.WarnPct, "block_pct": planlimits.BlockPct, "notes": notes})
}

// planLimitClear is POST /api/plan-limits/clear {tool, source, limit_id}:
// The owner removes a reading (a wrong or stale one that holds a tool back).
// The source's next genuine reading comes back on its own. Audited.
func (s *Server) planLimitClear(w http.ResponseWriter, r *http.Request) {
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	var req struct {
		Tool    string `json:"tool"`
		Source  string `json:"source"`
		LimitID string `json:"limit_id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.Tool != planlimits.ToolClaude && req.Tool != planlimits.ToolCodex {
		writeErr(w, http.StatusBadRequest, errors.New("tool must be claude or codex"))
		return
	}
	found, err := planlimits.Delete(s.DB, req.Tool, req.Source, req.LimitID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if !found {
		writeErr(w, http.StatusNotFound, errors.New("no such plan-limit reading"))
		return
	}
	where := s.whereOf(req.Source, s.deviceNames())
	if where == "" {
		where = "this machine"
	}
	text := fmt.Sprintf("plan-limit reading %s from %s cleared by %s", req.Tool, where, who)
	if err := events.Record(s.DB, "settings", "", text); err != nil {
		s.warn("audit event", err)
	}
	slog.Info("plan-limit reading cleared", "by", who, "tool", req.Tool, "source", req.Source)
	writeJSON(w, map[string]any{"ok": true})
}

// spendingProjects lists the projects a per-project daily budget can be set for, with what each
// spent today (the budget day in the budget zone); the server's own and tracked ones.
func (s *Server) spendingProjects(now time.Time) []map[string]any {
	out := []map[string]any{}
	names := s.projectNames()
	ids := make([]string, 0, len(names))
	for id := range names {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return names[ids[i]] < names[ids[j]] })
	for _, id := range ids {
		spent, _, err := dispatch.SpentTodayProject(s.DB, now.In(spending.Location(s.DB, s.Cfg)), id)
		if err != nil {
			s.warn("project spend", err)
		}
		out = append(out, map[string]any{"id": id, "name": names[id], "day_usd": spent})
	}
	return out
}
