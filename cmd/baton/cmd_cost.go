package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/planlimits"
	"baton/internal/projects"
	"baton/internal/usage"
)

func init() {
	register("ingest", "read new Claude Code and Codex usage", cmdIngest)
	register("cost", "cost report [--since 7d] [--by project|model|tool|day] [--top N] [--json]", cmdCost)
}

// ingest reads usage logs and records session events (capped, so a first full ingest stays quiet).
func ingest(ctx context.Context, e *env) (usage.Stats, error) {
	list, err := projects.List(e.db, projects.Filter{})
	if err != nil {
		return usage.Stats{}, err
	}
	var live []projects.Project
	for _, p := range list {
		if p.Track != projects.TrackIgnored {
			live = append(live, p)
		}
	}
	resolve := func(cwd string) string {
		if p, ok := projects.ForPathIn(live, cwd); ok {
			return p.ID
		}
		return ""
	}
	var st usage.Stats
	var errs []error
	for _, src := range usageSources(e.cfg) {
		s, err := usage.Ingest(ctx, e.db, src, resolve)
		st.Files += s.Files
		st.Records += s.Records
		st.NewSessions = append(st.NewSessions, s.NewSessions...)
		errs = append(errs, err)
	}
	// Claude's plan limits as `baton statusline` last saw them.
	errs = append(errs, planlimits.ImportStatusFile(e.db, e.cfg.DataDir, time.Now()))
	err = errors.Join(errs...)
	cutoff := time.Now().Add(-15 * time.Minute)
	for _, s := range st.NewSessions {
		if !s.Last.After(cutoff) {
			continue
		}
		// One event per session per 6 hours, however often ingest runs.
		text := fmt.Sprintf("%s session %s active (%s)", s.Tool, shortID(s.Session), s.Model)
		var n int
		_ = e.db.QueryRow(`SELECT count(*) FROM events WHERE kind = 'session' AND project_id = ? AND text = ? AND ts >= ?`,
			s.ProjectID, text, time.Now().Add(-6*time.Hour).Unix()).Scan(&n)
		if n == 0 {
			_ = events.Record(e.db, "session", s.ProjectID, text)
		}
	}
	return st, err
}

// usageSources are the usage logs to ingest: this user's, and in the server
// role also the agents' runs: each run has its own HOME, and the runner
// moves its session logs to <agent home>/logs/<run> (group-readable for
// Baton), which is ingested for known runs only (usage.Sources.RunLogs).
func usageSources(cfg config.Config) []usage.Sources {
	out := []usage.Sources{usage.DefaultSources()}
	if cfg.Role == config.RoleServer && cfg.Server.AgentHome != "" {
		out = append(out, usage.Sources{RunLogs: filepath.Join(cfg.Server.AgentHome, "logs")})
	}
	return out
}

func shortID(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func parseSince(s string) (time.Time, error) {
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil {
			return time.Time{}, fmt.Errorf("bad --since %q", s)
		}
		return time.Now().AddDate(0, 0, -n), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return time.Time{}, fmt.Errorf("bad --since %q (use 7d or 12h)", s)
	}
	return time.Now().Add(-d), nil
}

func cmdIngest(args []string, out io.Writer) int {
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	st, err := ingest(context.Background(), e)
	fmt.Fprintf(out, "%d files, %d records, %d sessions updated\n", st.Files, st.Records, len(st.NewSessions))
	if err != nil {
		fmt.Fprintln(out, "warning:", err)
	}
	return 0
}

func cmdCost(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("cost", flag.ContinueOnError)
	since := fs.String("since", "7d", "window, e.g. 7d, 30d, 12h")
	by := fs.String("by", "project", "project, model, tool or day")
	top := fs.Int("top", 0, "also list the N most expensive sessions")
	asJSON := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	from, err := parseSince(*since)
	if err != nil {
		return fail(err)
	}
	e, err := openEnv()
	if err != nil {
		return fail(err)
	}
	defer e.close()
	prices, err := usage.LoadPrices(config.PricesPath())
	if err != nil {
		return fail(err)
	}
	rows, err := usage.SummarizeWith(e.db, from, *by, prices)
	if err != nil {
		return fail(err)
	}
	names := projectNames(e)
	var tops []usage.SessionCost
	if *top > 0 {
		if tops, err = usage.TopSessionsWith(e.db, from, *top, prices); err != nil {
			return fail(err)
		}
	}
	if *asJSON {
		if err := json.NewEncoder(out).Encode(map[string]any{"rows": rows, "top": tops}); err != nil {
			return fail(err)
		}
		return 0
	}
	fmt.Fprintf(out, "API-equivalent cost since %s, by %s (not a bill)\n", from.Format("2006-01-02"), *by)
	var total float64
	for _, r := range rows {
		key := r.Key
		if *by == "project" {
			key = names(key)
		}
		total += r.USD
		unp := ""
		if r.Unpriced > 0 {
			unp = fmt.Sprintf("  (+%s unpriced tokens)", human(r.Unpriced))
		}
		fmt.Fprintf(out, "  %-40s $%9.2f  out %7s  cache r/w %7s/%7s  %3d sess%s\n", key, r.USD, human(r.Output), human(r.CacheRead), human(r.CacheWrite), r.Sessions, unp)
	}
	fmt.Fprintf(out, "  %-40s $%9.2f\n", "total", total)
	for _, s := range tops {
		fmt.Fprintf(out, "  top %s %-8.8s %-30s %-18s $%8.2f turns %5d avg ctx %s max %s\n", s.Tool, s.Session, names(s.Project), s.Model, s.USD, s.Turns, human(s.AvgContext), human(s.MaxContext))
	}
	return 0
}

func projectNames(e *env) func(string) string {
	list, _ := projects.List(e.db, projects.Filter{})
	m := map[string]string{}
	for _, p := range list {
		m[p.ID] = p.Name
	}
	return func(id string) string {
		if n, ok := m[id]; ok {
			return n
		}
		if id == "" {
			return usage.Unassigned
		}
		return id
	}
}

func human(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.1fG", float64(n)/1e9)
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return strconv.FormatInt(n, 10)
}
