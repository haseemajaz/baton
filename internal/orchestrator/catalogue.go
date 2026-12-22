package orchestrator

import (
	"fmt"
	"sort"
	"strings"

	"baton/internal/backlog"
	"baton/internal/projects"
	"baton/internal/satellite"
)

// Entry is a project the chat may file into: a tracked server project or a
// project a satellite reports in full. A work project with uploads off (only
// its pseudonym is known) is not an entry: nothing can be filed into it from
// here, and nothing about it may reach the prompt.
type Entry struct {
	ID      string
	Name    string
	Profile string
	// Where is "VM" for the server's own projects, else the satellite's name.
	Where string
	Mac   bool
	// Aliases are other names the owner may use for the project: its brain note's title and its
	// README's first heading (see aliasesFor).
	Aliases []string
	// Note is the project's brain note (vault path), Status the first lines of
	// its "## Status" section.
	Note, Status string
	// Open are up to MaxOpenTitles titles of items that are not Done.
	Open []string
	// ByStatus lists every item that is not Done as "T-1 title" under its status title ("Ready",
	// "Blocked", ...): the status facts Telegram answers from.
	ByStatus map[string][]string
}

// MaxStatusItems bounds the items kept per status in an Entry.
const MaxStatusItems = 30

func (e *Entry) track(status, id, title string) {
	if e.ByStatus == nil {
		e.ByStatus = map[string][]string{}
	}
	if l := e.ByStatus[status]; len(l) < MaxStatusItems {
		e.ByStatus[status] = append(l, id+" "+title)
	}
}

// MaxOpenTitles is how many open item titles an entry carries.
const MaxOpenTitles = 5

// Catalogue is the set of projects a message can be routed to.
type Catalogue struct {
	Entries []Entry
	byID    map[string]int
}

// Get returns the entry with the project id.
func (c *Catalogue) Get(id string) (Entry, bool) {
	if c == nil {
		return Entry{}, false
	}
	i, ok := c.byID[id]
	if !ok {
		return Entry{}, false
	}
	return c.Entries[i], true
}

// ByName finds an entry by its name or id (case-insensitively), else by a name, id or alias with the
// case and the Czech diacritics ignored ("Garden House", "garden house", "Gardén House"). An alias
// shared by two projects names neither.
func (c *Catalogue) ByName(name string) (Entry, bool) {
	name = strings.TrimSpace(name)
	if name == "" || c == nil {
		return Entry{}, false
	}
	for _, e := range c.Entries {
		if strings.EqualFold(e.Name, name) || strings.EqualFold(e.ID, name) {
			return e, true
		}
	}
	want := fold(name)
	found := -1
	for i, e := range c.Entries {
		if !e.answersTo(want) {
			continue
		}
		if found >= 0 {
			return Entry{}, false
		}
		found = i
	}
	if found < 0 {
		return Entry{}, false
	}
	return c.Entries[found], true
}

// answersTo: want (already folded) is the entry's name, id or one of its aliases.
func (e Entry) answersTo(want string) bool {
	if fold(e.Name) == want || fold(e.ID) == want {
		return true
	}
	for _, a := range e.Aliases {
		if fold(a) == want {
			return true
		}
	}
	return false
}

func newCatalogue(entries []Entry) *Catalogue {
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].Where != entries[j].Where {
			return entries[i].Where < entries[j].Where
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	c := &Catalogue{Entries: entries, byID: make(map[string]int, len(entries))}
	for i, e := range entries {
		c.byID[e.ID] = i
	}
	return c
}

// Catalogue lists the projects now. A project whose backlog or note cannot be
// read stays in the list without that part.
func (s *Service) Catalogue() (*Catalogue, error) {
	t := projects.TrackTracked
	own, err := projects.List(s.DB, projects.Filter{Track: &t})
	if err != nil {
		return nil, fmt.Errorf("orchestrator: projects: %w", err)
	}
	var out []Entry
	for _, p := range own {
		e := Entry{ID: p.ID, Name: p.Name, Profile: p.Profile, Where: s.localName(), Note: p.BrainNote}
		if doc, err := backlog.OpenStore(p.Path).Load(); err == nil {
			for _, it := range doc.Items() {
				if it.Status == backlog.Done {
					continue
				}
				e.track(it.Status.Title(), it.ID, it.Title)
				if len(e.Open) < MaxOpenTitles {
					e.Open = append(e.Open, it.ID+" "+it.Title)
				}
			}
		}
		e.Status = s.noteStatus(p.BrainNote)
		if !s.Cfg.IsWork(p.Profile) { // a work project gets no aliases at all
			e.Aliases = s.aliasesFor(p.Name, p.ID, p.Path, p.BrainNote)
		}
		out = append(out, e)
	}
	macs, err := satellite.MacProjects(s.DB, s.Cfg)
	if err != nil {
		return nil, fmt.Errorf("orchestrator: satellite projects: %w", err)
	}
	for _, m := range macs {
		if m.TotalsOnly || (!m.Upload && s.Cfg.IsWork(m.Profile)) {
			continue // pseudonymised: not offered, not described
		}
		e := Entry{ID: m.ID, Name: m.Name, Profile: m.Profile, Where: m.DeviceName, Mac: true}
		for _, it := range m.Items {
			if it.Status == backlog.Done.Title() {
				continue
			}
			e.track(it.Status, it.ID, it.Title)
			if len(e.Open) < MaxOpenTitles {
				e.Open = append(e.Open, it.ID+" "+it.Title)
			}
		}
		out = append(out, e)
	}
	return newCatalogue(out), nil
}

func (s *Service) localName() string { return "VM" }

// noteStatus is the first lines of the note's Status section, "" when the
// note or the vault is unreadable.
func (s *Service) noteStatus(rel string) string {
	if rel == "" || s.Vault.Root == "" {
		return ""
	}
	text, _, err := s.Vault.Status(rel)
	if err != nil {
		return ""
	}
	if s.Cfg.Policy().Mentions(text) {
		return "" // a Status that names a restricted term may carry a pseudonymised project's real name
	}
	return clip(strings.Join(strings.Fields(text), " "), 300)
}

// Options are the projects for the card's picker (writable ones only).
func (c *Catalogue) Options() []ProjectOption {
	out := make([]ProjectOption, 0, len(c.Entries))
	for _, e := range c.Entries {
		out = append(out, ProjectOption{ID: e.ID, Name: e.Name, Where: e.Where, Mac: e.Mac})
	}
	return out
}
