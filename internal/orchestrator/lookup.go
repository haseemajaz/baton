package orchestrator

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"baton/internal/backlog"
	"baton/internal/projects"
)

// A lookup is the one thing the model may ask Baton to look up per message (T-65): the catalogue,
// the facts and the picked notes do not answer every question ("find ember", "is the autopilot
// running", "what did T-4's run say"). Baton computes the answer in Go, from its own state, bounded
// and filtered like everything else the channel may see, and asks the model once more. The model
// never gets a tool: the lookup is data in the second prompt.

// Lookup kinds.
const (
	LookupProjects = "projects" // projects whose name, id or alias contains the query, tracked or not
	LookupItems    = "items"    // one project's backlog items with their notes
	LookupRuns     = "runs"     // recent agent runs (of one project, or all), outcome and summary
	LookupBrain    = "brain"    // notes of the vault that match the query's words
)

// LookupKinds are the kinds the schema accepts.
var LookupKinds = []string{LookupProjects, LookupItems, LookupRuns, LookupBrain}

// Bounds of a lookup.
const (
	MaxLookupQuery = 200
	MaxLookupChars = 4000
	lookupRows     = 12
	lookupNotes    = 5
)

// Lookup is what the model asked for.
type Lookup struct {
	Kind, Query string
}

// LookupResult is a lookup and what Baton found, for the second prompt.
type LookupResult struct {
	Lookup
	Text string
}

// lookup answers lk for the channel: d.full is what the channel may know exists (on Telegram no
// work project), so nothing else is ever named. The text is at most MaxLookupChars.
func (s *Service) lookup(ch Channel, d decideCtx, lk Lookup) string {
	var text string
	switch lk.Kind {
	case LookupProjects:
		text = s.lookupProjects(ch, d.full, lk.Query)
	case LookupItems:
		text = s.lookupItems(ch, d.full, lk.Query)
	case LookupRuns:
		text = s.lookupRuns(ch, d.full, lk.Query)
	case LookupBrain:
		text = s.lookupBrain(ch, lk.Query)
	}
	return clip(text, MaxLookupChars)
}

// hide is what the channel may show of a text: on Telegram one that names a restricted term is hidden.
func hide(ch Channel, s string, n int) string {
	if ch.Short && ch.Pol.Mentions(s) {
		return "(hidden)"
	}
	return clip(oneLine(s), n)
}

func (s *Service) lookupProjects(ch Channel, known *Catalogue, query string) string {
	want := fold(strings.TrimSpace(query))
	if want == "" {
		return "Give part of a project's name to search for."
	}
	var lines []string
	for _, e := range known.Entries {
		hit := strings.Contains(fold(e.Name), want) || strings.Contains(fold(e.ID), want)
		for _, a := range e.Aliases {
			hit = hit || strings.Contains(fold(a), want)
		}
		if !hit {
			continue
		}
		open := 0
		for _, l := range e.ByStatus {
			open += len(l)
		}
		line := fmt.Sprintf("%s | id %s | tracked, on %s | %d open items", oneLine(e.Name), e.ID, e.Where, open)
		if e.Note != "" {
			line += " | note " + hide(ch, e.Note, 160)
		}
		lines = append(lines, line)
	}
	// Projects Baton found on disk but does not track (new or ignored): named, so the owner can track
	// them in the browser. A work project is never named on Telegram.
	for _, track := range []int{projects.TrackNew, projects.TrackIgnored} {
		ps, err := projects.List(s.DB, projects.Filter{Track: &track})
		if err != nil {
			continue
		}
		for _, p := range ps {
			if ch.Short && (ch.Pol.IsWork(p.Profile) || ch.Pol.Mentions(p.Name) || ch.Pol.Mentions(p.Path)) {
				continue
			}
			if !strings.Contains(fold(p.Name), want) && !strings.Contains(fold(p.ID), want) {
				continue
			}
			state := "not tracked (new): Track it in the browser (Projects view) before Baton can work on it"
			if track == projects.TrackIgnored {
				state = "ignored: Baton never works on it unless the owner tracks it in the browser"
			}
			lines = append(lines, fmt.Sprintf("%s | id %s | %s", oneLine(p.Name), p.ID, state))
		}
	}
	if len(lines) == 0 {
		return fmt.Sprintf("No project matches %q.", clip(oneLine(query), 60))
	}
	if len(lines) > lookupRows {
		lines = append(lines[:lookupRows], fmt.Sprintf("(%d more)", len(lines)-lookupRows))
	}
	return strings.Join(lines, "\n")
}

func (s *Service) lookupItems(ch Channel, known *Catalogue, query string) string {
	e, ok := known.ByName(query)
	if !ok {
		return fmt.Sprintf("No project named %q. Use a name or id from the catalogue.", clip(oneLine(query), 60))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Backlog of %s (%s):\n", oneLine(e.Name), e.Where)
	if e.Mac {
		// A Mac project: Baton has the titles the Mac reported, not the notes.
		for _, st := range statusOrder {
			for _, t := range e.ByStatus[st] {
				fmt.Fprintf(&b, "- [%s] %s\n", st, hide(ch, t, 120))
			}
		}
		return b.String()
	}
	p, err := projects.Get(s.DB, e.ID)
	if err != nil {
		return "The backlog could not be read."
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return "The backlog could not be read."
	}
	done := 0
	for _, it := range doc.Items() {
		if it.Status == backlog.Done {
			done++
			continue
		}
		fmt.Fprintf(&b, "- [%s] %s %s", it.Status.Title(), it.ID, hide(ch, it.Title, 120))
		if it.Size != "" {
			fmt.Fprintf(&b, " (size %s)", it.Size)
		}
		if len(it.Tags) > 0 {
			fmt.Fprintf(&b, " %s", hide(ch, "#"+strings.Join(it.Tags, " #"), 120))
		}
		b.WriteString("\n")
		for _, n := range it.Notes {
			fmt.Fprintf(&b, "  %s: %s\n", hide(ch, n.Key, 40), hide(ch, n.Text, 200))
		}
	}
	fmt.Fprintf(&b, "(%d done items not listed)\n", done)
	return b.String()
}

// statusOrder is the order a Mac project's items are listed in.
var statusOrder = []string{"Needs decision", "In progress", "In review", "Ready", "Blocked"}

func (s *Service) lookupRuns(ch Channel, known *Catalogue, query string) string {
	var only string
	if q := strings.TrimSpace(query); q != "" {
		e, ok := known.ByName(q)
		if !ok {
			return fmt.Sprintf("No project named %q. Use a name or id from the catalogue, or an empty query for all runs.", clip(oneLine(q), 60))
		}
		only = e.ID
	}
	rows, err := s.DB.Query(`SELECT project_id, item_id, state, started, ended, usd, reason, summary FROM runs ORDER BY started DESC LIMIT 200`)
	if err != nil {
		return "The runs could not be read."
	}
	defer func() { _ = rows.Close() }()
	var lines []string
	for rows.Next() && len(lines) < lookupRows {
		var pid, item, state, reason, summary string
		var started, ended int64
		var usd float64
		if rows.Scan(&pid, &item, &state, &started, &ended, &usd, &reason, &summary) != nil {
			continue
		}
		if only != "" && pid != only {
			continue
		}
		e, ok := known.Get(pid)
		if !ok {
			continue // a work project on Telegram, or one Baton no longer tracks
		}
		line := fmt.Sprintf("%s %s: %s, started %s, $%.2f", oneLine(e.Name), item, state,
			time.Unix(started, 0).In(s.now().Location()).Format("Jan 2 15:04"), usd)
		if reason != "" {
			line += "; reason: " + hide(ch, reason, 120)
		}
		if summary != "" {
			line += "; summary: " + hide(ch, summary, 300)
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return "No runs found."
	}
	return strings.Join(lines, "\n")
}

func (s *Service) lookupBrain(ch Channel, query string) string {
	notes := s.notes() // the index skips any note that mentions a restricted term
	if ch.Short {
		notes = telegramNotes(notes)
	}
	ex := pickNotes(notes, query, lookupNotes)
	if len(ex) == 0 {
		return fmt.Sprintf("No note matches %q.", clip(oneLine(query), 60))
	}
	var b strings.Builder
	for _, x := range ex {
		fmt.Fprintf(&b, "[%s] %s: %s\n", x.Path, oneLine(x.Title), clip(x.Text, 600))
	}
	return b.String()
}

// validLookupKind reports whether k is a lookup kind.
func validLookupKind(k string) bool { return slices.Contains(LookupKinds, k) }
