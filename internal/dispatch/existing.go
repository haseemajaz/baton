package dispatch

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"baton/internal/backlog"
	"baton/internal/events"
	"baton/internal/gate"
)

// gateBaseOf is the commit an item's work started from: the base branch's commit the run branch
// forked at (base itself for a new branch). "" when git cannot tell, which gates everything.
func gateBaseOf(ctx context.Context, env []string, repo, baseSHA, startSHA string) string {
	if startSHA == "" || startSHA == baseSHA {
		return baseSHA
	}
	mb, err := Git(ctx, env, repo, "merge-base", baseSHA, startSHA)
	if err != nil {
		return ""
	}
	return mb
}

// TagGate marks a task Baton filed for findings its gate found already in the project.
const TagGate = "gate"

// Bounds of a filed fix task's body.
const (
	fixBodyLines = 20
	fixBodyRunes = 2000
)

// existingFix is the held task filed for one kind of pre-existing finding.
type existingFix struct {
	title, owner string
	tags         []string
}

// fixFor is the task for pre-existing findings of a gate check. Secrets need the owner (rotation or a
// reviewed .gitleaksignore entry); a TLS bypass and linter debt are agent work once the owner runs it.
func fixFor(check, owner string) existingFix {
	switch strings.TrimSuffix(check, gate.ExistingSuffix) {
	case "gitleaks":
		return existingFix{title: "Secrets in the history found by the gate: rotate them or mark reviewed false positives in .gitleaksignore",
			owner: owner, tags: []string{backlog.TagHeld, TagGate, "security"}}
	case "tls":
		return existingFix{title: "Remove the TLS verification bypass the gate found in the code",
			owner: "agent", tags: []string{backlog.TagHeld, TagGate, "security"}}
	}
	return existingFix{title: "Fix the " + check + " findings the gate found in files the runs did not change",
		owner: "agent", tags: []string{backlog.TagHeld, TagGate}}
}

// fileExistingFindings files, for each gate result that reports findings already there at the run's
// base (gate.Result.PreExisting), one held fix task per project and kind: a task with the same title
// that is not Done yet means it is filed already. Errors are logged; the run's outcome never depends
// on this.
func (d *Dispatcher) fileExistingFindings(r live, results []gate.Result) {
	for _, res := range results {
		if !res.PreExisting || r.proj.Path == "" {
			continue
		}
		fix := fixFor(res.Check, d.Cfg.Owner())
		var added *backlog.Item
		err := updateBacklog(r.proj.Path, func(doc *backlog.Document) error {
			for _, it := range doc.Items() {
				if it.Status != backlog.Done && it.Title == fix.title {
					return nil
				}
			}
			body := backlog.QuoteBody(strings.Split(res.Output, "\n"), fixBodyLines, fixBodyRunes)
			added = doc.Add(backlog.Item{Kind: backlog.KindTask, Title: fix.title, Status: backlog.Ready, Owner: fix.owner, Size: "s",
				Tags: fix.tags, Body: body,
				Notes: []backlog.Note{{Key: backlog.KeyContext, Text: fmt.Sprintf(
					"found by the gate of run %s (%s): already there before the run, so it did not block it; held: press Run in the browser", r.ID, res.Label())}}})
			return nil
		})
		if err != nil {
			slog.Warn("dispatch: filing a fix task for pre-existing findings", "run", r.ID, "check", res.Check, "err", err)
			continue
		}
		if added != nil {
			_ = events.Record(d.DB, "item_added", r.ProjectID, fmt.Sprintf("%s %s (pre-existing %s findings, run %s)", added.ID, added.Title, res.Check, r.ID))
		}
	}
}
