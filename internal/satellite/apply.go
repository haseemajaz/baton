package satellite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/brain"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/projects"
	"baton/internal/review"
	"baton/internal/state"
)

// CommandPayload is the payload of every command kind: the item and what
// The owner chose (Answer for decide, To and Note for move, Feedback for
// send_back, Reason for discard; run and merge need only the item).
type CommandPayload struct {
	Item   string `json:"item"`
	Answer string `json:"answer,omitempty"`
	To     string `json:"to,omitempty"`
	Note   string `json:"note,omitempty"`
	// At (CmdComment) is when the owner wrote the comment, RFC 3339.
	At       string `json:"at,omitempty"`
	Feedback string `json:"feedback,omitempty"`
	Reason   string `json:"reason,omitempty"`
	// Action is "pause" or "resume" (CmdDispatch).
	Action string `json:"action,omitempty"`
	// Title, Size, Body and Context describe the task of an add command
	// (the item is empty: the Mac assigns the id). Body lines are written
	// as given; the server has already made them safe.
	Title   string   `json:"title,omitempty"`
	Size    string   `json:"size,omitempty"`
	Body    []string `json:"body,omitempty"`
	Context string   `json:"context,omitempty"`
	// Tags (CmdAddHeld): "security" and/or "prod", which the message of a task filed from
	// Telegram named; anything else is dropped.
	Tags []string `json:"tags,omitempty"`
}

// Applier performs a server command on the Mac with the same actions as a
// click in the Mac's own UI (Client.Apply). It never pushes: Merge is the
// local merge commit, as in the local role.
type Applier struct {
	DB    *state.DB
	Cfg   config.Config
	Vault brain.Vault
	// Deps are the backlog actions' collaborators (decision hooks).
	Deps actions.Deps
	// Dispatcher starts Run commands; nil refuses them.
	Dispatcher *dispatch.Dispatcher
	// RunCtx bounds runs started by a command (the serve lifetime).
	RunCtx context.Context
}

// Apply runs one command and returns a short result for the ack.
func (a *Applier) Apply(cmd Command) (string, error) {
	_, local, _ := strings.Cut(cmd.ProjectKey, "/")
	p, err := projects.Get(a.DB, local)
	if err != nil {
		return "", fmt.Errorf("project %s: %w", cmd.ProjectKey, err)
	}
	if err := RefuseHomed(a.DB, config.RoleSatellite, p); err != nil { // the Applier runs on the Mac only
		return "", err
	}
	var pl CommandPayload
	if err := json.Unmarshal(cmd.Payload, &pl); err != nil {
		return "", fmt.Errorf("command payload: %w", err)
	}
	switch cmd.Kind {
	case CmdAdd:
		return a.add(p, pl, false)
	case CmdAddHeld:
		return a.add(p, pl, true)
	}
	if strings.TrimSpace(pl.Item) == "" {
		return "", errors.New("command payload names no item")
	}
	ctx := a.RunCtx
	if ctx == nil {
		ctx = context.Background()
	}
	// Never Ungated: a merge from the server lands only the run's gated commit (review.Merge pins it);
	// an ungated one is merged on the Mac itself.
	rd := review.Deps{DB: a.DB, Cfg: a.Cfg, Vault: a.Vault}
	switch cmd.Kind {
	case CmdDecide:
		it, err := actions.Decide(a.Deps, p, pl.Item, pl.Answer)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s decided: %s", it.ID, pl.Answer), nil
	case CmdMove:
		to, err := actions.StatusFromWord(pl.To)
		if err != nil {
			return "", err
		}
		it, err := actions.Move(a.Deps, p, pl.Item, to, pl.Note, false)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s moved to %s", it.ID, it.Status.Title()), nil
	case CmdComment:
		at, err := time.Parse(time.RFC3339, pl.At)
		if err != nil || at.After(time.Now()) {
			at = time.Now() // no usable time in the payload
		}
		it, err := actions.CommentAt(a.Deps, p, pl.Item, a.Cfg.Owner(), pl.Note, at.Local())
		if err != nil {
			return "", err
		}
		return it.ID + " commented", nil
	case CmdRun:
		if a.Dispatcher == nil {
			return "", errors.New("no dispatcher on this Mac")
		}
		r, err := a.Dispatcher.RunNow(ctx, p.ID, pl.Item)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s started run %s on %s", pl.Item, r.ID, r.Branch), nil
	case CmdMerge:
		if err := review.Merge(ctx, rd, p.ID, pl.Item); err != nil && !errors.Is(err, review.ErrFollowUp) {
			return "", err
		}
		return pl.Item + " merged", nil
	case CmdSendBack:
		fb := strings.TrimSpace(pl.Feedback)
		if fb == "" {
			return "", errors.New("send back needs feedback")
		}
		if err := review.SendBack(ctx, rd, p.ID, pl.Item, fb); err != nil {
			return "", err
		}
		return pl.Item + " sent back", nil
	case CmdDiscard:
		if err := review.Discard(ctx, rd, p.ID, pl.Item, strings.TrimSpace(pl.Reason)); err != nil && !errors.Is(err, review.ErrFollowUp) {
			return "", err
		}
		return pl.Item + " discarded", nil
	}
	return "", fmt.Errorf("unknown command %q", cmd.Kind)
}

// maxAddBody bounds an add command's body: lines and characters per line.
const (
	maxAddLines = 12
	maxAddTitle = 300
	maxAddLine  = 400
)

// add files a Ready @agent task, as the Board's add does.
func (a *Applier) add(p projects.Project, pl CommandPayload, held bool) (string, error) {
	// The payload comes from the server; what it carries is cleaned here too, so a hostile or
	// buggy payload cannot add an owner, a priority, a dependency or a note to the item.
	title := backlog.CleanTitle(pl.Title, maxAddTitle)
	if title == "" || utf8.RuneCountInString(pl.Title) > 1000 {
		return "", errors.New("add needs a title of 1 to 300 characters")
	}
	if pl.Size != "" && pl.Size != "s" && pl.Size != "m" && pl.Size != "l" {
		return "", fmt.Errorf("add: size %q: want s, m or l", pl.Size)
	}
	it := backlog.Item{Kind: backlog.KindTask, Title: title, Status: backlog.Ready, Owner: "agent", Size: pl.Size}
	if held {
		// #held always; #security / #prod when the message named them, so the dispatcher's own skip
		// still applies after Run has removed #held. Nothing else from the payload becomes a tag.
		it.Tags = append(it.Tags, backlog.TagHeld)
		for _, t := range []string{"security", "prod"} {
			if slices.Contains(pl.Tags, t) {
				it.Tags = append(it.Tags, t)
			}
		}
	}
	if c := strings.Join(strings.Fields(pl.Context), " "); c != "" {
		it.Notes = append(it.Notes, backlog.Note{Key: backlog.KeyContext, Text: backlog.NeutralizeDeps(c)})
	}
	if len(pl.Body) > maxAddLines {
		return "", fmt.Errorf("add: body has more than %d lines", maxAddLines)
	}
	for _, l := range pl.Body {
		if len(l) > maxAddLine {
			return "", fmt.Errorf("add: a body line is longer than %d characters", maxAddLine)
		}
	}
	it.Body = backlog.QuoteBody(pl.Body, maxAddLines, maxAddLines*maxAddLine)
	added, err := actions.Add(a.Deps, p, it)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s added: %s", added.ID, added.Title), nil
}
