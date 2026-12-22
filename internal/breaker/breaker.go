// Package breaker is the dispatcher's failure circuit breaker (T-56). Failures that come from the
// platform (the engine's API, the runner, the network, the host) must not empty the Ready queue
// into Blocked and burn the budget up to the daily cap, so:
//
//   - every project counts its consecutive failed runs; at the limit it is skipped for a while;
//   - infrastructure failures in any project, counted over a window, trip a global breaker that
//     stops every automatic start (dispatcher, routines, autopilot, Telegram /run) until a cheap
//     probe of the engine and the runner succeeds (with backoff) or the owner resets it;
//   - an item whose run failed for an infrastructure reason goes back to Ready and waits a random
//     five to fifteen minutes, a bounded number of times.
//
// State lives in the database (it survives a restart): breaker_projects, breaker_infra,
// item_retries and the setting breaker_global.
package breaker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/settings"
	"baton/internal/state"
)

// Kind is the class of a failure.
type Kind string

// The two classes: infrastructure failures say nothing about the task and may be retried later;
// task failures (the gates failed, the agent gave up, a reviewer rejected the change) block the item.
const (
	KindTask  Kind = "task"
	KindInfra Kind = "infra"
)

// KeyGlobal is the setting that holds the global breaker's state (JSON Global).
const KeyGlobal = "breaker_global"

// AlertName is the name of the ops alert raised while the global breaker is tripped.
const AlertName = "breaker"

// Global is the global breaker's state.
type Global struct {
	Tripped bool `json:"tripped"`
	// At is when it tripped (unix seconds); Reason is the failure that tipped it.
	At     int64  `json:"at,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Backoff is the wait (seconds) after the last failed probe; NextProbe when the next probe may run.
	Backoff   int64 `json:"backoff,omitempty"`
	NextProbe int64 `json:"next_probe,omitempty"`
	Probes    int   `json:"probes,omitempty"`
	// Healthy counts the healthy ticks since a probe ended the trip. Until HealthyTicks of them Backoff
	// keeps the wait the failed probes had grown to, and a new trip starts from it.
	Healthy int `json:"healthy,omitempty"`
}

// HealthyTicks is how many dispatcher ticks (30 s each) without an infrastructure failure end the
// memory of a grown backoff: 20 minutes, longer than an item's longest retry delay (15 min), so the
// items an outage requeued have run again before the breaker trusts the platform.
const HealthyTicks = 40

// Skip is a project the breaker holds back.
type Skip struct {
	ProjectID   string
	Until       time.Time
	Consecutive int
	Reason      string
}

// Text is the one-line reason shown in the dispatcher status and the Projects view.
func (s Skip) Text() string {
	return fmt.Sprintf("circuit breaker: %d failures in a row, skipped until %s (last: %s)", s.Consecutive, s.Until.Format("15:04"), s.Reason)
}

// Service is the breaker over one state database.
type Service struct {
	DB  *state.DB
	Cfg config.Breaker
	Now func() time.Time
	// Rand returns a number in [0, 1) for the jitter; nil = math/rand.
	Rand func() float64
	// Report raises the ops alert (one Telegram message) when the global breaker trips; Resolve
	// clears it when it resets. Either may be nil.
	Report  func(name, message string)
	Resolve func(name, message string)

	mu sync.Mutex
}

func (s *Service) cfg() config.Breaker { return s.Cfg.Effective() }

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) rnd() float64 {
	if s.Rand != nil {
		return s.Rand()
	}
	return rand.Float64()
}

// Outcome is what recording a failure caused.
type Outcome struct {
	// ProjectSkipped: the project reached the limit and is skipped until Until.
	ProjectSkipped bool
	Until          time.Time
	// Tripped: this failure tripped the global breaker.
	Tripped bool
}

// RecordFailure is RecordItemFailure for a failure of no known item (counted on its own).
func (s *Service) RecordFailure(projectID, reason string, kind Kind) Outcome {
	return s.RecordItemFailure(projectID, "", reason, kind)
}

// RecordItemFailure counts a failed run of an item. A failure of the infra kind also counts toward
// the global breaker, each item once per window: one item failing again and again says more about the
// item than about the platform. Never called for a run that was cancelled.
func (s *Service) RecordItemFailure(projectID, itemID, reason string, kind Kind) Outcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	now, c := s.now(), s.cfg()
	var out Outcome
	reason = clip(reason, 200)
	if projectID != "" {
		if _, err := s.DB.Exec(`INSERT INTO breaker_projects (project_id, consecutive, last_reason, last_at) VALUES (?, 1, ?, ?)
			ON CONFLICT(project_id) DO UPDATE SET consecutive = consecutive + 1, last_reason = excluded.last_reason, last_at = excluded.last_at`,
			projectID, reason, now.Unix()); err != nil {
			slog.Warn("breaker: record failure", "project", projectID, "err", err)
		}
		var n int
		_ = s.DB.QueryRow(`SELECT consecutive FROM breaker_projects WHERE project_id = ?`, projectID).Scan(&n)
		if n >= c.ProjectFailures {
			until := now.Add(time.Duration(c.ProjectSkipMin) * time.Minute)
			if _, err := s.DB.Exec(`UPDATE breaker_projects SET skip_until = ? WHERE project_id = ?`, until.Unix(), projectID); err == nil {
				out.ProjectSkipped, out.Until = true, until
				_ = events.Record(s.DB, "breaker_project", projectID, fmt.Sprintf("%d failures in a row; skipped until %s (%s)", n, until.Format("15:04"), reason))
			}
		}
	}
	if kind != KindInfra {
		return out
	}
	if _, err := s.DB.Exec(`INSERT INTO breaker_infra (at, project_id, item_id, reason) VALUES (?, ?, ?, ?)`, now.Unix(), projectID, itemID, reason); err != nil {
		slog.Warn("breaker: record infra failure", "err", err)
	}
	cutoff := now.Add(-time.Duration(c.WindowMin) * time.Minute).Unix()
	_, _ = s.DB.Exec(`DELETE FROM breaker_infra WHERE at < ?`, cutoff)
	var n int
	// A row without an item (from before 00027, or an unknown item) counts on its own.
	_ = s.DB.QueryRow(`SELECT COUNT(DISTINCT CASE WHEN item_id = '' THEN 'row ' || id ELSE project_id || '/' || item_id END)
		FROM breaker_infra WHERE at >= ?`, cutoff).Scan(&n)
	if n >= c.InfraFailures && !s.global().Tripped {
		s.trip(now, fmt.Sprintf("%d infrastructure failures of different items within %d min; last: %s", n, c.WindowMin, reason))
		out.Tripped = true
	}
	return out
}

// RecordSuccess is a run that reached In review: the project's streak and skip end, and the infra
// failure window is cleared (the platform works).
func (s *Service) RecordSuccess(projectID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if projectID != "" {
		_, _ = s.DB.Exec(`DELETE FROM breaker_projects WHERE project_id = ?`, projectID)
	}
	_, _ = s.DB.Exec(`DELETE FROM breaker_infra`)
}

// EngineOK notes that an agent ran to its end without an engine or platform error (whatever the
// gates then said): the infra failure window is cleared. A tripped breaker stays until a probe or a reset.
func (s *Service) EngineOK() {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.DB.Exec(`DELETE FROM breaker_infra`)
}

func (s *Service) trip(now time.Time, reason string) {
	c := s.cfg()
	g := Global{Tripped: true, At: now.Unix(), Reason: reason,
		Backoff: min(max(s.global().Backoff, int64(c.ProbeMin)*60), int64(c.ProbeMaxMin)*60)}
	g.NextProbe = now.Add(s.jitter(time.Duration(g.Backoff) * time.Second)).Unix()
	s.save(g)
	_ = events.Record(s.DB, "breaker_tripped", "", reason)
	slog.Warn("breaker: tripped, no run starts until a probe succeeds or the owner resets it", "reason", reason)
	if s.Report != nil {
		s.Report(AlertName, "Baton stopped starting agents: "+reason+". It probes the engine and the runner and resumes by itself; reset it in the browser, or with /resume in Telegram.")
	}
}

// jitter adds up to a quarter of d.
func (s *Service) jitter(d time.Duration) time.Duration {
	return d + time.Duration(s.rnd()*float64(d)/4)
}

func (s *Service) global() Global {
	var g Global
	if raw := settings.Get(s.DB, KeyGlobal, ""); raw != "" {
		_ = json.Unmarshal([]byte(raw), &g)
	}
	return g
}

func (s *Service) save(g Global) {
	b, _ := json.Marshal(g)
	if err := settings.Set(s.DB, KeyGlobal, string(b)); err != nil {
		slog.Error("breaker: save state", "err", err)
	}
}

// State returns the global breaker's state.
func (s *Service) State() Global {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.global()
}

// Tripped reports whether the global breaker is tripped. A database that cannot be read counts as
// not tripped (a broken breaker must not stop work for ever) but dispatch fails closed elsewhere.
func (s *Service) Tripped() bool { return s.State().Tripped }

// HealthyTick notes a dispatcher tick with the breaker closed; HealthyTicks of them in a row without
// an infrastructure failure in the window end the memory of a grown probe backoff.
func (s *Service) HealthyTick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.global()
	if g.Tripped || g.Backoff == 0 {
		return
	}
	var n int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM breaker_infra WHERE at >= ?`,
		s.now().Add(-time.Duration(s.cfg().WindowMin)*time.Minute).Unix()).Scan(&n); err != nil {
		return
	}
	g.Healthy++
	switch {
	case n > 0 && g.Healthy == 1:
		return // already at the start
	case n > 0:
		g.Healthy = 0
	case g.Healthy >= HealthyTicks:
		g = Global{}
	}
	s.save(g)
}

// Reset clears the global breaker (who: "the owner", "Telegram"), its grown backoff, the infra failure
// window and every project's skip. It reports whether the breaker was tripped.
func (s *Service) Reset(who string) bool { return s.reset(who, false) }

// reset is Reset; with keepBackoff (a probe that worked) the grown backoff stays for HealthyTicks.
func (s *Service) reset(who string, keepBackoff bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.global()
	var next Global
	if keepBackoff {
		next.Backoff = g.Backoff
	}
	_, _ = s.DB.Exec(`DELETE FROM breaker_infra`)
	_, _ = s.DB.Exec(`UPDATE breaker_projects SET skip_until = 0, consecutive = 0`)
	if g != next {
		s.save(next)
	}
	if !g.Tripped {
		return false
	}
	_ = events.Record(s.DB, "breaker_reset", "", "global circuit breaker reset by "+who)
	slog.Info("breaker: reset", "by", who)
	if s.Resolve != nil {
		s.Resolve(AlertName, "Agents start again (breaker reset by "+who+")")
	}
	return true
}

// ResetProject ends one project's streak and skip.
func (s *Service) ResetProject(projectID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.DB.Exec(`DELETE FROM breaker_projects WHERE project_id = ?`, projectID)
}

// Probe runs probe when the breaker is tripped and its next probe is due: success resets the
// breaker (the grown wait is remembered until HealthyTicks), a failure doubles the wait (up to
// probe_max_min, with jitter). It reports whether a
// probe ran and whether it succeeded. A nil probe is a success (the wait alone then ends the trip).
func (s *Service) Probe(ctx context.Context, probe func(context.Context) error) (ran, ok bool) {
	s.mu.Lock()
	g, now := s.global(), s.now()
	s.mu.Unlock()
	if !g.Tripped || now.Unix() < g.NextProbe {
		return false, false
	}
	var err error
	if probe != nil {
		err = probe(ctx)
	}
	if err == nil {
		s.reset("probe", true)
		return true, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cfg()
	g = s.global()
	if !g.Tripped {
		return true, false // reset meanwhile
	}
	g.Probes++
	g.Backoff = min(max(g.Backoff*2, int64(c.ProbeMin)*60), int64(c.ProbeMaxMin)*60)
	g.NextProbe = s.now().Add(s.jitter(time.Duration(g.Backoff) * time.Second)).Unix()
	s.save(g)
	slog.Info("breaker: probe failed, trying again later", "err", err, "in", time.Duration(g.Backoff)*time.Second)
	return true, false
}

// ProjectSkip reports why a project is held back now ("" skip = none).
func (s *Service) ProjectSkip(projectID string) (Skip, bool) {
	var sk Skip
	var until int64
	err := s.DB.QueryRow(`SELECT consecutive, last_reason, skip_until FROM breaker_projects WHERE project_id = ?`, projectID).
		Scan(&sk.Consecutive, &sk.Reason, &until)
	if err != nil || until <= s.now().Unix() {
		return Skip{}, false
	}
	sk.ProjectID, sk.Until = projectID, time.Unix(until, 0)
	return sk, true
}

// Skipped lists the projects held back now.
func (s *Service) Skipped() []Skip {
	rows, err := s.DB.Query(`SELECT project_id, consecutive, last_reason, skip_until FROM breaker_projects WHERE skip_until > ? ORDER BY project_id`, s.now().Unix())
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []Skip
	for rows.Next() {
		var sk Skip
		var until int64
		if rows.Scan(&sk.ProjectID, &sk.Consecutive, &sk.Reason, &until) == nil {
			sk.Until = time.Unix(until, 0)
			out = append(out, sk)
		}
	}
	return out
}

// RetryDelay is how long an item waits after an infrastructure failure: retry_min_min to
// retry_max_min, random.
func (s *Service) RetryDelay() time.Duration {
	c := s.cfg()
	lo, hi := time.Duration(c.RetryMinMin)*time.Minute, time.Duration(c.RetryMaxMin)*time.Minute
	return lo + time.Duration(s.rnd()*float64(hi-lo))
}

// NoteInfraRetry records that the item's run failed for an infrastructure reason and says when it
// may run again. ok is false once the item has been requeued retry_max times: it must be Blocked.
func (s *Service) NoteInfraRetry(projectID, itemID, reason string) (after time.Time, ok bool, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cfg()
	now := s.now()
	after = now.Add(s.RetryDelay())
	if _, err := s.DB.Exec(`INSERT INTO item_retries (project_id, item_id, infra_failures, retry_after, reason) VALUES (?, ?, 1, ?, ?)
		ON CONFLICT(project_id, item_id) DO UPDATE SET infra_failures = infra_failures + 1, retry_after = excluded.retry_after, reason = excluded.reason`,
		projectID, itemID, after.Unix(), clip(reason, 200)); err != nil {
		return time.Time{}, false, 0
	}
	_ = s.DB.QueryRow(`SELECT infra_failures FROM item_retries WHERE project_id = ? AND item_id = ?`, projectID, itemID).Scan(&n)
	if n > c.RetryMax {
		_, _ = s.DB.Exec(`UPDATE item_retries SET retry_after = 0 WHERE project_id = ? AND item_id = ?`, projectID, itemID)
		return time.Time{}, false, n
	}
	return after, true, n
}

// RestartRequeue reports whether an item whose run a restart interrupted may be requeued: once,
// never twice (the second interruption blocks it).
func (s *Service) RestartRequeue(projectID, itemID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	_ = s.DB.QueryRow(`SELECT restart_requeues FROM item_retries WHERE project_id = ? AND item_id = ?`, projectID, itemID).Scan(&n)
	if n >= 1 {
		return false
	}
	_, err := s.DB.Exec(`INSERT INTO item_retries (project_id, item_id, restart_requeues) VALUES (?, ?, 1)
		ON CONFLICT(project_id, item_id) DO UPDATE SET restart_requeues = restart_requeues + 1`, projectID, itemID)
	return err == nil
}

// ClearItem forgets an item's retry state (its run reached In review, or the owner moved it).
func (s *Service) ClearItem(projectID, itemID string) {
	_, _ = s.DB.Exec(`DELETE FROM item_retries WHERE project_id = ? AND item_id = ?`, projectID, itemID)
}

// Waiting returns the items ("project/item") that must not start before the returned time.
func Waiting(db *state.DB, now time.Time) (map[string]time.Time, error) {
	rows, err := db.Query(`SELECT project_id, item_id, retry_after FROM item_retries WHERE retry_after > ?`, now.Unix())
	if err != nil {
		return nil, fmt.Errorf("item retries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	m := map[string]time.Time{}
	for rows.Next() {
		var p, i string
		var at int64
		if err := rows.Scan(&p, &i, &at); err != nil {
			return nil, err
		}
		m[p+"/"+i] = time.Unix(at, 0)
	}
	return m, rows.Err()
}

// ErrTripped refuses an automatic start while the global breaker is tripped.
var ErrTripped = errors.New("circuit breaker tripped")

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
