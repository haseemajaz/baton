package satellite

import (
	"context"
	"fmt"
	"time"

	"baton/internal/events"
	"baton/internal/gitsync"
	"baton/internal/state"
)

// ProtectionChecker is an optional capability of a RepoEnsurer: it reports
// what is wrong with the protection of a repo's default branch (nil =
// protected). The bot cannot set protection, so Baton only warns.
type ProtectionChecker interface {
	ProtectionWarnings(ctx context.Context, owner, name string) []string
}

// ProtectionTimeout (a variable so tests can shorten it) caps one protection check. It runs inside a request the
// Mac gives 30 s, and a finished move must never fail because of a slow
// Forgejo.
var ProtectionTimeout = 5 * time.Second

// ProtectionState is a server-homed repo and its last protection check.
type ProtectionState struct {
	ProjectID string
	Name      string // project name
	Repo      string // forgejo owner/name
	Checked   int64  // unix time of the last check, 0 = never
	Note      string // what to do; "" = protected
}

// RecordProtection stores the result of a protection check for a server-homed
// project: no warnings means protected.
func RecordProtection(db *state.DB, projectID string, now time.Time, warnings []string) error {
	return gitsync.RecordProtection(db, projectID, now, warnings)
}

// ProtectionStates lists the server-homed repos with their last check.
func ProtectionStates(db *state.DB) ([]ProtectionState, error) {
	rows, err := db.Query(`SELECT h.project_id, COALESCE(p.name, h.project_id), h.forgejo_repo, h.protection_checked, h.protection_note
		FROM project_home h LEFT JOIN projects p ON p.id = h.project_id
		WHERE h.home = 'server' AND COALESCE(h.forgejo_repo, '') != '' ORDER BY h.forgejo_repo`)
	if err != nil {
		return nil, fmt.Errorf("protection states: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ProtectionState
	for rows.Next() {
		var st ProtectionState
		if err := rows.Scan(&st.ProjectID, &st.Name, &st.Repo, &st.Checked, &st.Note); err != nil {
			return nil, fmt.Errorf("protection states: %w", err)
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// protectionWarnings checks (capped at ProtectionTimeout), stores the result
// for the Setup checklist and records an event when the branch is not
// protected. It returns nil when Repos cannot check.
func (s *Server) protectionWarnings(ctx context.Context, projectID, owner, name string) []string {
	pc, ok := s.Repos.(ProtectionChecker)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, ProtectionTimeout)
	defer cancel()
	warnings := pc.ProtectionWarnings(ctx, owner, name)
	if err := RecordProtection(s.DB, projectID, s.now(), warnings); err != nil {
		s.log().Error("home move: record protection", "repo", owner+"/"+name, "error", err)
	}
	for _, w := range warnings {
		_ = events.Record(s.DB, "home", projectID, "home move: "+w)
	}
	return warnings
}
