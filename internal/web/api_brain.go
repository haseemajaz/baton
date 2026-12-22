package web

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"time"

	"baton/internal/brain"
	"baton/internal/knowledge"
)

// brainFeedLimit bounds the feed in GET /api/brain.
const brainFeedLimit = 100

type coverageJSON struct {
	ProjectID   string   `json:"project_id"`
	Name        string   `json:"name"`
	Profile     string   `json:"profile"`
	Note        string   `json:"note"`
	NoteUpdated *string  `json:"note_updated"`
	Reads7d     int      `json:"reads_7d"`
	Writes7d    int      `json:"writes_7d"`
	LastCommit  *string  `json:"last_commit"`
	Stale       bool     `json:"stale"`
	Suggestions []string `json:"suggestions"`
}

type brainEventJSON struct {
	TS          string `json:"ts"`
	Tool        string `json:"tool"`
	Session     string `json:"session"`
	ProjectID   string `json:"project_id"`
	Project     string `json:"project"`
	Op          string `json:"op"`
	Target      string `json:"target"`
	Origin      string `json:"origin"`
	ObsidianURL string `json:"obsidian_url"`
}

// brainView serves the Brain view: vault health, per-project note coverage,
// how sessions used the brain in the last 7 days, and the newest brain events.
func (s *Server) brainView(w http.ResponseWriter, _ *http.Request) {
	now := s.now()
	health, err := s.Vault.Health()
	if err != nil {
		// The rest of the view is still useful; empty health shows the problem. A local install
		// that never named a vault is not a problem to warn about.
		if !s.vaultAbsentButOptional() {
			s.warn("brain health", err)
		}
		health = brain.Health{Folders: map[string]int{}, Conflicts: []string{}}
	}
	if health.Folders == nil {
		health.Folders = map[string]int{}
	}
	if health.Conflicts == nil {
		health.Conflicts = []string{}
	}
	tracked, err := s.tracked()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	cov, err := knowledge.Coverage(s.DB, s.Vault, tracked, now)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	coverage := make([]coverageJSON, 0, len(cov))
	for _, c := range cov {
		coverage = append(coverage, coverageJSON{ProjectID: c.ProjectID, Name: c.Name, Profile: c.Profile, Note: c.Note,
			NoteUpdated: rfc(c.NoteUpdated), Reads7d: c.Reads7d, Writes7d: c.Writes7d, LastCommit: rfc(c.LastCommit),
			Stale: c.Stale, Suggestions: nonNil(c.Suggestions)})
	}
	usage, err := knowledge.Usage(s.DB, now.Add(-7*24*time.Hour))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if usage.TopNotes == nil {
		usage.TopNotes = []knowledge.NoteCount{}
	}
	evs, err := knowledge.Feed(s.DB, s.Cfg.Vault(), brainFeedLimit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	feed := make([]brainEventJSON, 0, len(evs))
	for _, e := range evs {
		tool, session := e.Tool, e.Session
		if e.Origin == "baton" {
			tool, session = "baton", ""
		}
		feed = append(feed, brainEventJSON{TS: rfcOr(e.TS), Tool: tool, Session: session, ProjectID: e.ProjectID,
			Project: e.Project, Op: e.Op, Target: e.Target, Origin: e.Origin, ObsidianURL: e.ObsidianURL})
	}
	writeJSON(w, map[string]any{"health": health, "coverage": coverage, "usage": usage, "feed": feed})
}

// vaultAbsentButOptional: no vault is expected on this install (config.VaultOptional) and the vault
// folder is not there. A missing note inside an existing vault does not count.
func (s *Server) vaultAbsentButOptional() bool {
	if !s.Cfg.VaultOptional() {
		return false
	}
	_, err := os.Stat(s.Vault.Root)
	return errors.Is(err, fs.ErrNotExist)
}

func (s *Server) warn(msg string, err error) {
	if s.Log != nil {
		s.Log.Warn(msg, "err", err)
	}
}
