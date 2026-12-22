package web

import (
	"baton/internal/safego"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/satellite"
)

// protectionCheckParallel and protectionCheckBudget bound a recheck of all
// moved repos: a few Forgejo calls at a time, and well under Cloudflare's
// 100 s request limit.
const (
	protectionCheckParallel = 4
	protectionCheckBudget   = 60 * time.Second
)

// protectionStep lists the moved repos whose default branch is unprotected
// (or could not be checked). The result is the one stored when the move
// cloned the repo or when the owner last pressed Check again: loading Setup
// never calls Forgejo. The bot cannot set protection, so the step only tells
// The owner what to do by hand.
func (s *Server) protectionStep() setupStep {
	st := setupStep{ID: "protection", Title: "Branch protection on moved repos", Required: false,
		Action: stepAction{Kind: "go", Label: "Open the board", Route: "board"}}
	if s.Protection != nil {
		st.Action = stepAction{Kind: "check-protection", Label: "Check again"}
	}
	states, err := satellite.ProtectionStates(s.DB)
	if err != nil {
		st.Status, st.Detail = StepAttn, "moved repos unreadable: "+err.Error()
		return st
	}
	var bad, unchecked []satellite.ProtectionState
	for _, p := range states {
		switch {
		case p.Note != "":
			bad = append(bad, p)
		case p.Checked == 0:
			unchecked = append(unchecked, p)
		}
	}
	switch {
	case len(states) == 0:
		st.Status, st.Detail = StepDone, "No repo has been moved to the server yet. After a home move, Baton checks that the repo's base branch (main, or the default branch of an adopted repo) is protected in Forgejo."
	case len(bad) > 0:
		st.Status = StepAttn
		var b strings.Builder
		fmt.Fprintf(&b, "%d of %d moved repos need a branch protection rule on their default branch (Baton's Forgejo bot has no admin rights, so this is by hand). Then press Check again.", len(bad), len(states))
		for i, p := range bad {
			if i == 3 {
				fmt.Fprintf(&b, "\n... and %d more: %s", len(bad)-3, repoNames(bad[3:]))
				break
			}
			b.WriteString("\n" + p.Note)
		}
		st.Detail = b.String()
	case len(unchecked) > 0:
		st.Status = StepOptional
		st.Detail = fmt.Sprintf("%d of %d moved repos have not been checked yet (moved before the check existed): %s. Press Check now.", len(unchecked), len(states), repoNames(unchecked))
		if s.Protection != nil {
			st.Action.Label = "Check now"
		}
	default:
		st.Status = StepDone
		st.Detail = fmt.Sprintf("All %d moved repos have a protected default branch. Baton cannot see whether force push and deletion are off in the rule; check that when you create it.", len(states))
	}
	return st
}

func repoNames(ps []satellite.ProtectionState) string {
	names := make([]string, len(ps))
	for i, p := range ps {
		names[i] = p.Repo
	}
	return strings.Join(names, ", ")
}

// setupProtectionCheck is POST /api/setup/protection/check: re-reads the
// default-branch protection of every moved repo from Forgejo (read-only) and
// stores the result. Forgejo is called only here and at move time.
func (s *Server) setupProtectionCheck(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.Role != config.RoleServer {
		writeErr(w, http.StatusConflict, errors.New("moved repos are checked on the server"))
		return
	}
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	if s.Protection == nil {
		writeErr(w, http.StatusNotImplemented, errors.New("this server cannot check Forgejo branch protection"))
		return
	}
	if !s.protectionMu.TryLock() {
		writeErr(w, http.StatusConflict, errors.New("a check is already running; wait for it to finish"))
		return
	}
	defer s.protectionMu.Unlock()
	states, err := satellite.ProtectionStates(s.DB)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// A few repos at a time, and the whole run under protectionCheckBudget
	// (Cloudflare cuts a request at 100 s). A result caused by the request
	// ending or the budget running out is not stored: it says nothing about
	// the repo.
	ctx, cancel := context.WithTimeout(r.Context(), protectionCheckBudget)
	defer cancel()
	var (
		mu        sync.Mutex
		attention int
		checked   int
		wg        sync.WaitGroup
		sem       = make(chan struct{}, protectionCheckParallel)
	)
	for _, p := range states {
		owner, name, ok := strings.Cut(p.Repo, "/")
		if !ok {
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			safego.Do("protection check", func() {
				cctx, ccancel := context.WithTimeout(ctx, satellite.ProtectionTimeout)
				warnings := s.Protection.ProtectionWarnings(cctx, owner, name)
				ccancel()
				if ctx.Err() != nil {
					return
				}
				if err := satellite.RecordProtection(s.DB, p.ProjectID, s.now(), warnings); err != nil {
					s.warn("record protection", err)
				}
				mu.Lock()
				checked++
				if len(warnings) > 0 {
					attention++
				}
				mu.Unlock()
			})
		}()
	}
	wg.Wait()
	_ = events.Record(s.DB, "home", "", fmt.Sprintf("branch protection of %d of %d moved repos re-checked by %s: %d need attention", checked, len(states), who, attention))
	writeJSON(w, map[string]any{"checked": checked, "total": len(states), "attention": attention})
}
