// Package actions holds the backlog operations shared by the CLI, the MCP
// server and the HTTP API, so all three record events and brain entries the
// same way.
package actions

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"baton/internal/backlog"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/state"
)

// Deps are the collaborators an action needs.
type Deps struct {
	DB *state.DB
	// BeforeDecide runs before a decision is written (retro apply). Its error
	// leaves the decision open; Decide returns it wrapped in ErrNotDecided.
	BeforeDecide func(p projects.Project, it backlog.Item, answer string) error
	// OnDecide runs after a decision was written (brain append).
	// Its error is returned as a warning, the backlog change stays.
	OnDecide func(p projects.Project, it backlog.Item, answer string) error
	Now      func() time.Time
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// ItemRef is an item with the project it belongs to.
type ItemRef struct {
	Project projects.Project
	Item    backlog.Item
	// Waiting are the dependencies of Item that are not Done yet (see
	// backlog.Document.Waiting).
	Waiting []string
	// Cycle: Item waits, through other unfinished tasks, for itself.
	Cycle bool
}

// ErrAgentCannotDecide is returned when an agent tries to answer a decision.
var ErrAgentCannotDecide = errors.New("decisions are answered by the owner only; propose with decision_propose")

// ErrNotDecided wraps a BeforeDecide error: nothing was written.
var ErrNotDecided = errors.New("decision not saved")

// List returns items of the given projects, optionally filtered by status.
func List(ps []projects.Project, statuses ...backlog.Status) ([]ItemRef, []error) {
	var out []ItemRef
	var errs []error
	for _, p := range ps {
		doc, err := backlog.OpenStore(p.Path).Load()
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.Name, err))
			continue
		}
		for _, it := range doc.Items() {
			if len(statuses) > 0 && !containsStatus(statuses, it.Status) {
				continue
			}
			out = append(out, ItemRef{Project: p, Item: *it, Waiting: doc.Waiting(it), Cycle: doc.InCycle(it)})
		}
	}
	return out, errs
}

func containsStatus(ss []backlog.Status, s backlog.Status) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// Add appends an item to the project's backlog and records an event.
func Add(d Deps, p projects.Project, it backlog.Item) (backlog.Item, error) {
	var added backlog.Item
	err := backlog.OpenStore(p.Path).Update(func(doc *backlog.Document) error {
		added = *doc.Add(it)
		return nil
	})
	if err != nil {
		return added, err
	}
	_ = events.Record(d.DB, "item_added", p.ID, fmt.Sprintf("%s %s", added.ID, added.Title))
	return added, nil
}

// Move changes an item's status and optionally sets a note ("Key: text").
// byAgent forbids closing or moving decisions.
func Move(d Deps, p projects.Project, id string, to backlog.Status, note string, byAgent bool) (backlog.Item, error) {
	var moved backlog.Item
	err := backlog.OpenStore(p.Path).Update(func(doc *backlog.Document) error {
		it := doc.Find(id)
		if it == nil {
			return fmt.Errorf("%s: no item %s", p.Name, id)
		}
		if byAgent && it.Kind == backlog.KindDecision && (to == backlog.Done || it.Status == backlog.NeedsDecision) {
			return ErrAgentCannotDecide
		}
		if err := doc.Move(id, to); err != nil {
			return err
		}
		if note != "" {
			k, v, ok := strings.Cut(note, ":")
			if !ok || !backlog.IsNoteKey(strings.TrimSpace(k)) {
				return fmt.Errorf("note must be `Key: text` with key one of %v", backlog.NoteKeys)
			}
			if err := doc.SetNote(id, strings.TrimSpace(k), strings.TrimSpace(v)); err != nil {
				return err
			}
		}
		moved = *doc.Find(id)
		return nil
	})
	if err != nil {
		return moved, err
	}
	_ = events.Record(d.DB, "item_moved", p.ID, fmt.Sprintf("%s %s -> %s", id, moved.Title, to.Title()))
	return moved, nil
}

// Comment adds the owner's comment to an item of any status. The event names the item, not the text.
func Comment(d Deps, p projects.Project, id, by, text string) (backlog.Item, error) {
	return CommentAt(d, p, id, by, text, d.now())
}

// CommentAt is Comment with the time the owner wrote it (a satellite applies it later).
func CommentAt(d Deps, p projects.Project, id, by, text string, at time.Time) (backlog.Item, error) {
	var out backlog.Item
	err := backlog.OpenStore(p.Path).Update(func(doc *backlog.Document) error {
		if err := doc.AddComment(id, by, at, text); err != nil {
			return err
		}
		out = *doc.Find(id)
		return nil
	})
	if err != nil {
		return out, err
	}
	_ = events.Record(d.DB, "item_comment", p.ID, fmt.Sprintf("%s %s: comment by %s", out.ID, out.Title, by))
	return out, nil
}

// Decide answers a decision (the owner only): BeforeDecide runs first and can
// veto it, then the answer is written, then OnDecide runs.
func Decide(d Deps, p projects.Project, id, answer string) (backlog.Item, error) {
	var decided backlog.Item
	if d.BeforeDecide != nil {
		if strings.TrimSpace(answer) == "" {
			return decided, fmt.Errorf("backlog: empty decision for %s", id)
		}
		doc, err := backlog.OpenStore(p.Path).Load()
		if err != nil {
			return decided, err
		}
		cur := doc.Find(id)
		if cur == nil {
			return decided, fmt.Errorf("%s: no item %s", p.Name, id)
		}
		if herr := d.BeforeDecide(p, *cur, answer); herr != nil {
			return decided, fmt.Errorf("%w: %w", ErrNotDecided, herr)
		}
	}
	err := backlog.OpenStore(p.Path).Update(func(doc *backlog.Document) error {
		if doc.Find(id) == nil {
			return fmt.Errorf("%s: no item %s", p.Name, id)
		}
		if err := doc.Decide(id, answer, d.now()); err != nil {
			return err
		}
		decided = *doc.Find(id)
		return nil
	})
	if err != nil {
		return decided, err
	}
	_ = events.Record(d.DB, "decision", p.ID, fmt.Sprintf("%s %s: %s", id, decided.Title, answer))
	if d.OnDecide != nil {
		if herr := d.OnDecide(p, decided, answer); herr != nil {
			return decided, fmt.Errorf("decision saved, follow-up failed: %w", herr)
		}
	}
	return decided, nil
}

// StatusFromWord maps CLI/API words to a Status.
func StatusFromWord(w string) (backlog.Status, error) {
	switch strings.ToLower(strings.TrimSpace(w)) {
	case "decision", "needs-decision", "needs decision":
		return backlog.NeedsDecision, nil
	case "ready", "todo":
		return backlog.Ready, nil
	case "doing", "in-progress", "in progress", "progress":
		return backlog.InProgress, nil
	case "review", "in-review", "in review":
		return backlog.InReview, nil
	case "blocked":
		return backlog.Blocked, nil
	case "done":
		return backlog.Done, nil
	}
	if s, ok := backlog.ParseStatus(w); ok {
		return s, nil
	}
	return 0, fmt.Errorf("unknown status %q (ready, doing, review, blocked, done)", w)
}
