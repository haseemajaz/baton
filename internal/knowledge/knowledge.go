// Package knowledge turns brain use into numbers for the Brain view: per-project note coverage
// and staleness, how sessions use the brain, and a feed of brain events. It only reads the state
// database, the vault and project git history; recording brain events is internal/agents' job.
package knowledge

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"baton/internal/brain"
	"baton/internal/projects"
	"baton/internal/state"
)

const (
	window          = 7 * 24 * time.Hour
	staleAge        = 30 * 24 * time.Hour
	staleCommits    = 10
	gitTimeout      = 5 * time.Second
	topNotesLimit   = 10
	historySuffix   = "_History"
	noteExtension   = ".md"
	opRead, opWrite = "read", "write"
)

// ProjectCoverage is one project's brain note coverage.
//
// NoteUpdated is the note file's mtime (zero when no note is linked or it is missing). Reads7d and
// Writes7d count brain_events in the 7 days before now whose target is the note or its sibling
// <Note>_History.md. LastCommit is the newest commit date (zero without git history). Stale: the
// note exists and the project has commits newer than the note by more than 30 days, or at least
// 10 commits since the note's mtime. Suggestions are brain.Match candidates for a project without
// a linked note (never nil).
type ProjectCoverage struct {
	ProjectID   string    `json:"project_id"`
	Name        string    `json:"name"`
	Profile     string    `json:"profile"`
	Note        string    `json:"note"`
	NoteUpdated time.Time `json:"note_updated"`
	Reads7d     int       `json:"reads_7d"`
	Writes7d    int       `json:"writes_7d"`
	LastCommit  time.Time `json:"last_commit"`
	Stale       bool      `json:"stale"`
	Suggestions []string  `json:"suggestions"`
}

// Coverage reports note coverage for list (normally the tracked projects), in list order.
// Git failures (no repo, no commits, timeout) leave the git fields zero instead of failing.
func Coverage(db *state.DB, vault brain.Vault, list []projects.Project, now time.Time) ([]ProjectCoverage, error) {
	reads, writes, err := noteOps(db, now.Add(-window))
	if err != nil {
		return nil, err
	}
	var notes []string // loaded only when a project needs suggestions
	notesLoaded := false
	out := make([]ProjectCoverage, 0, len(list))
	for _, p := range list {
		c := ProjectCoverage{ProjectID: p.ID, Name: p.Name, Profile: p.Profile, Note: p.BrainNote, Suggestions: []string{}}
		if p.Git {
			c.LastCommit = lastCommit(p.Path)
		}
		if p.BrainNote == "" {
			if !notesLoaded {
				notes, _ = vault.ProjectNotes() // no suggestions when the vault is unreadable
				notesLoaded = true
			}
			if m := brain.Match(lastElem(p.Name), notes); m != nil {
				c.Suggestions = m
			}
			out = append(out, c)
			continue
		}
		key := noteKey(p.BrainNote)
		c.Reads7d = reads[key]
		c.Writes7d = writes[key] + writes[key+strings.ToLower(historySuffix)]
		if fi, err := os.Stat(filepath.Join(vault.Root, filepath.FromSlash(p.BrainNote))); err == nil {
			c.NoteUpdated = fi.ModTime()
			if !c.LastCommit.IsZero() {
				c.Stale = c.LastCommit.Sub(c.NoteUpdated) > staleAge || commitsSince(p.Path, c.NoteUpdated) >= staleCommits
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// noteOps counts read and write brain events per note key since the given time.
// brain_events.ts and agent_sessions.last_seen are Unix milliseconds (written by internal/agents).
func noteOps(db *state.DB, since time.Time) (reads, writes map[string]int, err error) {
	rows, err := db.Query(`SELECT op, target, count(*) FROM brain_events
		WHERE ts >= ? AND op IN (?, ?) AND target != '' GROUP BY op, target`, since.UnixMilli(), opRead, opWrite)
	if err != nil {
		return nil, nil, fmt.Errorf("knowledge note ops: %w", err)
	}
	defer func() { _ = rows.Close() }()
	reads, writes = map[string]int{}, map[string]int{}
	for rows.Next() {
		var op, target string
		var n int
		if err := rows.Scan(&op, &target, &n); err != nil {
			return nil, nil, fmt.Errorf("knowledge note ops: %w", err)
		}
		if op == opRead {
			reads[noteKey(target)] += n
		} else {
			writes[noteKey(target)] += n
		}
	}
	return reads, writes, rows.Err()
}

// noteKey normalises a vault-relative note path for comparison: slashes, no leading "./" or "/",
// no .md extension, case-folded (APFS is case-insensitive).
func noteKey(p string) string {
	p = path.Clean("/" + strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"))
	p = strings.TrimPrefix(p, "/")
	if strings.HasSuffix(strings.ToLower(p), noteExtension) {
		p = p[:len(p)-len(noteExtension)]
	}
	return strings.ToLower(p)
}

func lastElem(name string) string {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		return name[i+1:]
	}
	return name
}

// git runs a read-only git command in dir with a timeout and returns trimmed stdout.
func git(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func lastCommit(dir string) time.Time {
	out, err := git(dir, "log", "-1", "--format=%ct", "HEAD")
	if err != nil {
		return time.Time{}
	}
	sec, err := strconv.ParseInt(out, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(sec, 0)
}

// commitsSince counts commits on HEAD with a commit date after t (0 on any git error).
func commitsSince(dir string, t time.Time) int {
	out, err := git(dir, "rev-list", "--count", "--since="+t.Format(time.RFC3339), "HEAD")
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(out)
	if err != nil {
		return 0
	}
	return n
}

// NoteCount is a note and how often it was read.
type NoteCount struct {
	Note  string `json:"note"`
	Reads int    `json:"reads"`
}

// UsageStats describes how sessions used the brain since a point in time.
//
// Sessions counts agent_sessions seen since then; WithContext and WithWrite count those with at
// least one brain_context call or note write (brain_remember) by the same tool and session.
// CodeSessionsNoWrite counts sessions that edited code since then (events of kind "edit", text
// "<tool> session <short id>") without any brain write: lessons possibly lost. TopNotes are the
// most read notes since then (at most 10, never nil).
type UsageStats struct {
	Sessions            int         `json:"sessions"`
	WithContext         int         `json:"with_context"`
	WithWrite           int         `json:"with_write"`
	CodeSessionsNoWrite int         `json:"code_sessions_no_write"`
	TopNotes            []NoteCount `json:"top_notes"`
}

// Usage computes UsageStats for activity at or after since.
func Usage(db *state.DB, since time.Time) (UsageStats, error) {
	u := UsageStats{TopNotes: []NoteCount{}}
	err := db.QueryRow(`SELECT count(*),
			coalesce(sum(EXISTS (SELECT 1 FROM brain_events b WHERE b.tool = s.tool AND b.session = s.session AND b.op = 'context')), 0),
			coalesce(sum(EXISTS (SELECT 1 FROM brain_events b WHERE b.tool = s.tool AND b.session = s.session AND b.op = 'write')), 0)
		FROM agent_sessions s WHERE s.last_seen >= ?`, since.UnixMilli()).Scan(&u.Sessions, &u.WithContext, &u.WithWrite)
	if err != nil {
		return u, fmt.Errorf("knowledge usage: %w", err)
	}
	if u.CodeSessionsNoWrite, err = codeSessionsNoWrite(db, since); err != nil {
		return u, err
	}
	rows, err := db.Query(`SELECT target, count(*) AS n FROM brain_events
		WHERE ts >= ? AND op = 'read' AND target != '' GROUP BY target ORDER BY n DESC, target LIMIT ?`, since.UnixMilli(), topNotesLimit)
	if err != nil {
		return u, fmt.Errorf("knowledge top notes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var nc NoteCount
		if err := rows.Scan(&nc.Note, &nc.Reads); err != nil {
			return u, fmt.Errorf("knowledge top notes: %w", err)
		}
		u.TopNotes = append(u.TopNotes, nc)
	}
	return u, rows.Err()
}

// codeSessionsNoWrite counts distinct sessions with an edit event since `since` and no brain
// write. The edit event names the session by a prefix of its id (last word of the text).
func codeSessionsNoWrite(db *state.DB, since time.Time) (int, error) {
	rows, err := db.Query(`SELECT DISTINCT text FROM events WHERE kind = 'edit' AND ts >= ?`, since.Unix())
	if err != nil {
		return 0, fmt.Errorf("knowledge edits: %w", err)
	}
	seen := map[string]bool{}
	var short []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("knowledge edits: %w", err)
		}
		f := strings.Fields(text)
		if len(f) == 0 || seen[f[len(f)-1]] {
			continue
		}
		seen[f[len(f)-1]] = true
		short = append(short, f[len(f)-1])
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	n := 0
	for _, s := range short {
		var wrote bool
		err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM brain_events WHERE op = 'write' AND session != ''
			AND substr(session, 1, ?) = ?)`, len(s), s).Scan(&wrote)
		if err != nil {
			return 0, fmt.Errorf("knowledge edits: %w", err)
		}
		if !wrote {
			n++
		}
	}
	return n, nil
}

// BrainEvent is one brain_events row with its project name. ObsidianURL opens the target note
// in Obsidian; it is empty for ops whose target is not a note (context, search, log).
type BrainEvent struct {
	ID          int64     `json:"id"`
	TS          time.Time `json:"ts"`
	Tool        string    `json:"tool"`
	Session     string    `json:"session"`
	ProjectID   string    `json:"project_id"`
	Project     string    `json:"project"`
	Op          string    `json:"op"`
	Target      string    `json:"target"`
	Origin      string    `json:"origin"`
	ObsidianURL string    `json:"obsidian_url"`
}

// Feed returns brain events newest first; limit <= 0 means all. vault is
// the Obsidian vault name for the events' links (config vault_name).
func Feed(db *state.DB, vault string, limit int) ([]BrainEvent, error) {
	q := `SELECT b.id, b.ts, b.tool, b.session, b.project_id, coalesce(p.name, ''), b.op, b.target, b.origin
		FROM brain_events b LEFT JOIN projects p ON p.id = b.project_id ORDER BY b.ts DESC, b.id DESC`
	var args []any
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("knowledge feed: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []BrainEvent{}
	for rows.Next() {
		var e BrainEvent
		var ts int64
		if err := rows.Scan(&e.ID, &ts, &e.Tool, &e.Session, &e.ProjectID, &e.Project, &e.Op, &e.Target, &e.Origin); err != nil {
			return nil, fmt.Errorf("knowledge feed: %w", err)
		}
		e.TS = time.UnixMilli(ts)
		if isNoteOp(e.Op) {
			e.ObsidianURL = ObsidianURL(vault, e.Target)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func isNoteOp(op string) bool { return slices.Contains([]string{opRead, opWrite, "review"}, op) }

// ObsidianURL returns obsidian://open?vault=<vault>&file=<note path without .md>, both
// percent-encoded (spaces as %20); without a vault name the vault parameter is left out
// (Obsidian opens the last vault). It returns "" for an empty path.
func ObsidianURL(vault, rel string) string {
	rel = strings.TrimPrefix(strings.TrimSpace(filepath.ToSlash(rel)), "/")
	rel = strings.TrimSuffix(rel, noteExtension)
	if rel == "" {
		return ""
	}
	esc := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
	if vault == "" {
		return "obsidian://open?file=" + esc(rel)
	}
	return "obsidian://open?vault=" + esc(vault) + "&file=" + esc(rel)
}
