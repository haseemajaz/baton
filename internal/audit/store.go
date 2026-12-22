package audit

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"baton/internal/backlog"
	"baton/internal/projects"
	"baton/internal/state"
)

// Proposal statuses stored in proposals.status.
const (
	StatusOpen      = "open"
	StatusAccepted  = "accepted"
	StatusDismissed = "dismissed"
)

// ErrNotFound is returned for an unknown proposal ID.
var ErrNotFound = errors.New("proposal not found")

// ErrDismissed is returned when accepting a dismissed proposal.
var ErrDismissed = errors.New("proposal was dismissed")

// Proposal is a suggested backlog item that the owner has not accepted yet.
// Kind is 'D' or 'T'. Body lines of the form `Key: text` with a backlog note
// key (Context, Options, Recommendation, ...) become notes on Accept.
type Proposal struct {
	ID        int64
	ProjectID string
	FP        string
	Kind      byte
	Title     string
	Body      string
	Priority  int
	Tags      []string // without '#'
	Status    string
	Created   time.Time // set when loaded from the store
}

func normTags(tags []string) []string {
	var out []string
	for _, t := range tags {
		t = strings.ReplaceAll(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(t), "#")), " ", "-")
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func validate(p Proposal) error {
	switch {
	case p.Kind != 'D' && p.Kind != 'T':
		return fmt.Errorf("proposal %q: kind must be D or T, got %q", p.Title, p.Kind)
	case p.ProjectID == "" || p.FP == "" || strings.TrimSpace(p.Title) == "":
		return fmt.Errorf("proposal %q: project, fp and title are required", p.Title)
	case p.Priority < 0 || p.Priority > 3:
		return fmt.Errorf("proposal %q: priority must be 0..3", p.Title)
	}
	return nil
}

// Save inserts proposals as open. A proposal whose (project, fp) already
// exists in any status (open, accepted, dismissed) is skipped, so a dismissed
// finding never comes back. Returns the number inserted.
func Save(db *state.DB, ps []Proposal) (added int, err error) {
	for _, p := range ps {
		if err := validate(p); err != nil {
			return 0, err
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, fmt.Errorf("save proposals: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	now := time.Now().Unix()
	for _, p := range ps {
		res, err := tx.Exec(`INSERT INTO proposals (project_id, fp, kind, title, body, priority, tags, status, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (project_id, fp) DO NOTHING`,
			p.ProjectID, p.FP, string(rune(p.Kind)), p.Title, p.Body, p.Priority,
			strings.Join(normTags(p.Tags), " "), StatusOpen, now)
		if err != nil {
			return 0, fmt.Errorf("save proposal %s: %w", p.FP, err)
		}
		if n, _ := res.RowsAffected(); n == 1 {
			added++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("save proposals: %w", err)
	}
	return added, nil
}

// Propose saves a single proposal (for the gate and the retro). kind is "D"
// or "T". An existing fingerprint is a no-op.
func Propose(db *state.DB, projectID, fp, kind, title, body string, prio int, tags ...string) error {
	if len(kind) != 1 {
		return fmt.Errorf("proposal %q: kind must be D or T, got %q", title, kind)
	}
	_, err := Save(db, []Proposal{{
		ProjectID: projectID, FP: fp, Kind: strings.ToUpper(kind)[0], Title: title,
		Body: body, Priority: prio, Tags: tags,
	}})
	return err
}

const proposalCols = `id, project_id, fp, kind, title, body, priority, tags, status, created_at`

func scanProposal(sc interface{ Scan(...any) error }) (Proposal, error) {
	var p Proposal
	var kind, tags string
	var created int64
	if err := sc.Scan(&p.ID, &p.ProjectID, &p.FP, &kind, &p.Title, &p.Body, &p.Priority, &tags, &p.Status, &created); err != nil {
		return Proposal{}, err
	}
	p.Created = time.Unix(created, 0)
	if kind != "" {
		p.Kind = kind[0]
	}
	p.Tags = strings.Fields(tags)
	return p, nil
}

// ListOpen returns open proposals of a project ("" = all projects), most
// urgent first (p1..p3, then unprioritised), then oldest first.
func ListOpen(db *state.DB, projectID string) ([]Proposal, error) {
	q := `SELECT ` + proposalCols + ` FROM proposals WHERE status = ?`
	args := []any{StatusOpen}
	if projectID != "" {
		q += ` AND project_id = ?`
		args = append(args, projectID)
	}
	q += ` ORDER BY CASE priority WHEN 0 THEN 9 ELSE priority END, id`
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("list proposals: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Proposal
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, fmt.Errorf("scan proposal: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list proposals: %w", err)
	}
	return out, nil
}

// Get returns one proposal by ID.
func Get(db *state.DB, id int64) (Proposal, error) {
	p, err := scanProposal(db.QueryRow(`SELECT `+proposalCols+` FROM proposals WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Proposal{}, fmt.Errorf("%w: %d", ErrNotFound, id)
	}
	if err != nil {
		return Proposal{}, fmt.Errorf("get proposal %d: %w", id, err)
	}
	return p, nil
}

// Item converts the proposal into a backlog item: D -> Needs decision,
// T -> Ready, with fp set and note-key body lines turned into notes.
func (p Proposal) Item() backlog.Item {
	it := backlog.Item{
		Kind: backlog.Kind(p.Kind), Title: p.Title, Priority: p.Priority,
		Tags: normTags(p.Tags), FP: p.FP, Status: backlog.Ready,
	}
	if it.Kind == backlog.KindDecision {
		it.Status = backlog.NeedsDecision
	}
	for _, l := range strings.Split(strings.ReplaceAll(p.Body, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(l) == "" {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimSpace(l), ":")
		if ok && backlog.IsNoteKey(k) {
			it.Notes = append(it.Notes, backlog.Note{Key: k, Text: strings.TrimSpace(v)})
			continue
		}
		it.Body = append(it.Body, strings.TrimRight(l, " \t"))
	}
	return it
}

// Accept writes the proposal into the project's BACKLOG.md (with its fp
// token) and marks it accepted. If BACKLOG.md already holds an item with that
// fp, nothing is added and that item's ID is returned, so accepting twice is
// safe. A dismissed proposal cannot be accepted. backlog.ErrConflict means
// BACKLOG.md changed during the write; the proposal stays open.
func Accept(db *state.DB, id int64) (itemID string, err error) {
	p, err := Get(db, id)
	if err != nil {
		return "", err
	}
	if p.Status == StatusDismissed {
		return "", fmt.Errorf("%w: %d", ErrDismissed, id)
	}
	proj, err := projects.Get(db, p.ProjectID)
	if err != nil {
		return "", fmt.Errorf("accept proposal %d: %w", id, err)
	}
	err = backlog.OpenStore(proj.Path).Update(func(d *backlog.Document) error {
		for _, it := range d.Items() {
			if it.FP != "" && strings.EqualFold(it.FP, p.FP) {
				itemID = it.ID
				return nil
			}
		}
		itemID = d.Add(p.Item()).ID
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("accept proposal %d: %w", id, err)
	}
	if _, err := db.Exec(`UPDATE proposals SET status = ? WHERE id = ?`, StatusAccepted, id); err != nil {
		return itemID, fmt.Errorf("accept proposal %d: %w", id, err)
	}
	return itemID, nil
}

// Dismiss marks an open proposal dismissed; its fingerprint is then never
// proposed again for that project. Dismissing twice is a no-op; an accepted
// proposal cannot be dismissed.
func Dismiss(db *state.DB, id int64) error {
	p, err := Get(db, id)
	if err != nil {
		return err
	}
	switch p.Status {
	case StatusDismissed:
		return nil
	case StatusAccepted:
		return fmt.Errorf("proposal %d is already accepted", id)
	}
	if _, err := db.Exec(`UPDATE proposals SET status = ? WHERE id = ? AND status = ?`, StatusDismissed, id, StatusOpen); err != nil {
		return fmt.Errorf("dismiss proposal %d: %w", id, err)
	}
	return nil
}
