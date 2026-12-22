package telegram

import (
	"fmt"
	"strings"

	"baton/internal/orchestrator"
	"baton/internal/restrict"
)

// AutopilotReport is what the autopilot tells the owner: an auto-merge or a run that needs him. The
// outcome names are the autopilot package's.
type AutopilotReport struct {
	Outcome, Project, ItemID, Title, Summary, Detail string
	Findings                                         []string
	// Restricted: nothing goes out for a work project (the autopilot never covers one; this is the
	// safety net).
	Restricted bool
	// Policy says which text is hidden; it is built from the configuration (config.Config.Policy).
	Policy restrict.Policy
}

// autopilotReasons say why a run needs the owner, per outcome (English, Czech).
var autopilotReasons = map[string][2]string{
	"risky":         {"it is tagged #security or #prod", "má tag #security nebo #prod"},
	"denied":        {"it touches files that always need you", "mění soubory, které vždy potřebují tebe"},
	"too_big":       {"the change is too big for auto-merge", "změna je na automatické sloučení příliš velká"},
	"gate":          {"the gate did not pass", "kontroly neprošly"},
	"not_approved":  {"the reviewer did not approve it", "recenzent ji neschválil"},
	"review_failed": {"the review could not be done", "recenzi se nepodařilo provést"},
	"merge_failed":  {"the merge did not go through", "sloučení se nepovedlo"},
	"capped":        {"the daily auto-merge cap is reached", "denní limit automatických sloučení je vyčerpán"},
	"waiting":       {"it waits (the reviewer cannot start now)", "čeká (recenzent teď nemůže začít)"},
}

// MergeLine is an auto-merge as one summary line ("<project> <item>: <title>. <summary>"), without
// the "Autopilot merged" prefix and without a link; ok is false when nothing may be sent (a work project).
func MergeLine(r AutopilotReport) (line string, ok bool) {
	if r.Restricted {
		return "", false
	}
	return clip(oneLine(mergeLine(r)), mergeLineRunes), true
}

func mergeLine(r AutopilotReport) string {
	line := fmt.Sprintf("%s %s: %s.", safeTitle(r.Policy, r.Project, 40), safeTitle(r.Policy, r.ItemID, 12), safeTitle(r.Policy, r.Title, 70))
	if s := safeTitle(r.Policy, r.Summary, 120); s != "" && s != "(hidden)" {
		line += " " + s
	}
	return line
}

// AutopilotMessage is the Telegram text of a report in the owner's language, with link (the Board) at
// the end; ok is false when nothing may be sent. Titles, summaries and findings that mention a restricted term
// are hidden: what is written here goes through a third party.
func AutopilotMessage(r AutopilotReport, l orchestrator.Lang, link string) (title, body string, ok bool) {
	if r.Restricted {
		return "", "", false
	}
	name := safeTitle(r.Policy, r.Project, 40)
	item := safeTitle(r.Policy, r.ItemID, 12)
	task := safeTitle(r.Policy, r.Title, 70)
	var b strings.Builder
	if r.Outcome == "merged" {
		b.WriteString(l.Tr("Autopilot merged ", "Autopilot sloučil ") + mergeLine(r))
	} else {
		reason, known := autopilotReasons[r.Outcome]
		if !known {
			reason = [2]string{"it needs you", "potřebuje tebe"}
		}
		fmt.Fprintf(&b, l.Tr("%s %s: %s needs you, %s.", "%s %s: %s potřebuje tebe, %s."), name, item, task, l.Tr(reason[0], reason[1]))
		if d := safeTitle(r.Policy, r.Detail, 100); d != "" {
			b.WriteString(" " + d + ".")
		}
		if len(r.Findings) > 0 {
			b.WriteString(l.Tr(" Reviewer: ", " Recenzent: ") + safeTitle(r.Policy, r.Findings[0], 120))
		}
	}
	text := b.String()
	if link == "" {
		return "Baton", clip(oneLine(text), 480), true
	}
	return "Baton", clip(oneLine(text), max(40, 478-len(link))) + " " + link, true
}
