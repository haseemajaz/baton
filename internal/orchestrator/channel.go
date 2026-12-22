package orchestrator

import (
	"context"
	"fmt"
	"strings"

	"baton/internal/restrict"
)

// Channel is where a message came from. The browser chat and Telegram share the model call, the
// schema and the caps; the channel picks the thread, the model, the projects on offer and how short
// the answer is.
type Channel struct {
	Name string
	// Model overrides orchestrator.model ("" = it).
	Model string
	// Short asks for answers of at most 300 characters, takes a few short brain excerpts, offers
	// only projects Baton may file into from the phone and never starts anything on the model's
	// say-so (a filing may still start on its own when the autostart switch is on, see release).
	Short bool
	// Facts is the status data of the prompt (Short channels).
	Facts string
	// Lang, when set, is the language of Baton's own texts for the message: the caller (the Telegram
	// bot) has already decided it, so its replies and the orchestrator's never differ in language.
	// "" = decided from the message and the thread.
	Lang Lang
	// Pol says what Telegram's third parties must not see: work projects and texts that mention a
	// restricted term. Set for the Telegram channel; the browser chat shows everything.
	Pol restrict.Policy
}

// WebChannel is the browser chat.
var WebChannel = Channel{Name: "ask"}

// TelegramChannel is the Telegram chat with its own model (telegram.model) and the facts a status
// question is answered from.
func (s *Service) TelegramChannel(facts string) Channel {
	return Channel{Name: "telegram", Model: s.Cfg.Telegram.Model, Short: true, Facts: facts, Pol: s.Cfg.Policy()}
}

func (c Channel) threadKey() string {
	if c.Name == "telegram" {
		return telegramThreadKey
	}
	return threadKey
}

// catalogue is the projects the channel may file into. Telegram offers the server's own projects
// and the private projects of the Macs, never work ones: what Baton says there goes through a
// third party. A task for a Mac project is queued as an add command and appears when the Mac is online.
func (c Channel) catalogue(full *Catalogue) *Catalogue {
	if !c.Short {
		return full
	}
	var keep []Entry
	for _, e := range full.Entries {
		if !c.offers(e) {
			continue
		}
		// What Telegram's model sees may be repeated on the phone: titles and statuses that name
		// a restricted term are hidden even in a private project.
		e.Open = append([]string(nil), e.Open...)
		for i, t := range e.Open {
			if c.Pol.Mentions(t) {
				e.Open[i] = "(hidden)"
			}
		}
		if c.Pol.Mentions(e.Status) {
			e.Status = ""
		}
		keep = append(keep, e)
	}
	return newCatalogue(keep)
}

func (c Channel) offers(e Entry) bool { return telegramOffers(c.Pol, e) }

// known is the projects the channel may tell exist. The browser knows all of them. Telegram's reply
// goes through a third party and a reply that confirms a guess is a probe, so a work project (any
// project of the work profile) is not known there: a guess at its name, id or alias is answered exactly like a
// name that does not exist.
func (c Channel) known(full *Catalogue) *Catalogue {
	if !c.Short {
		return full
	}
	var keep []Entry
	for _, e := range full.Entries {
		if !c.Pol.IsWork(e.Profile) {
			keep = append(keep, e)
		}
	}
	return newCatalogue(keep)
}

// telegramOffers: any project that is not a work project, on the server or on a Mac (T-43; before,
// Mac projects were not offered). The catalogue holds no pseudonymised project.
func telegramOffers(pol restrict.Policy, e Entry) bool { return !pol.IsWork(e.Profile) }

// notHere says why a project is not filed into from this channel; unknown is what the caller says
// of a name that does not exist (see telegramRefusal).
func (c Channel) notHere(e Entry, l Lang, unknown string) string {
	return telegramRefusal(c.Pol, e, l, unknown)
}

// noProjectText is /add's answer to a name that is no project (a work project and a pseudonym
// included: Telegram does not know them).
func noProjectText(l Lang, name string) string {
	return fmt.Sprintf(l.Tr("no project %q", "žádný projekt %q"), clip(oneLine(name), 40))
}

// couldNotTellText is the answer when the model named no project that could be found.
func couldNotTellText(l Lang, cat *Catalogue) string {
	return fmt.Sprintf(l.Tr("I could not tell which project that belongs to. Start the message with the project, like \"%s: ...\".",
		"Nepoznal jsem, do kterého projektu to patří. Začni zprávu názvem projektu, třeba \"%s: ...\"."), exampleProject(cat))
}

// telegramRefusal is the answer for a project Telegram does not offer. Telegram does not know that a
// work project exists (Channel.known), so no caller gets here with one; if one ever does, the
// answer is exactly what the caller says of a name that does not exist (unknown), never the
// project's name. Every other project is offered, so the second answer is only a safety net.
func telegramRefusal(pol restrict.Policy, e Entry, l Lang, unknown string) string {
	if pol.IsWork(e.Profile) {
		return unknown
	}
	return l.Tr("That project is not available from Telegram. Use Ask in the browser.", "Tento projekt není z Telegramu dostupný. Použij Ask v prohlížeči.")
}

// ErrNotFromHere refuses to file into a project the channel does not offer.
var ErrNotFromHere = fmt.Errorf("%w: not from this channel", ErrInvalid)

// AddHeld files one task as Ready under the project named name (a name or id of a server project
// or of a Mac's private project): the /add command. The title is cleaned like a model's
// (backlog.CleanTitle); no model is called. The task carries #held, so no dispatcher starts it on
// its own and only the owner pressing Run in the browser does, unless the autostart switch is on and
// the server project's agents are allowed (see release); a Mac project always gets it held, as an
// add_held command, and the task appears when the Mac is online. who is the audit identity.
func (s *Service) AddHeld(ctx context.Context, name, title, who string, l Lang) (Result, error) {
	full, err := s.Catalogue()
	if err != nil {
		return Result{}, err
	}
	name = strings.TrimSpace(name)
	// A work project (a pseudonym too) is as unknown here as a name that does not exist.
	ch := s.TelegramChannel("")
	e, ok := ch.known(full).ByName(name)
	if !ok || !telegramOffers(ch.Pol, e) {
		return Result{}, fmt.Errorf("%w: %s", ErrInvalid, noProjectText(l, name))
	}
	t := cleanTitle(title)
	if t == "" {
		return Result{}, fmt.Errorf("%w: %s", ErrInvalid, l.Tr("there is no title", "chybí název"))
	}
	// An /add is self-contained: its risk tags come from its own title only. It neither reads the
	// conversation nor ends it, so a card filed later still sees the turns before the /add.
	tasks := []Task{withRisk(Task{Title: t, Size: "m"}, riskTags(title))}
	if e.Mac {
		_, res, err := s.fileMac(e, tasks, false, true, who)
		return res, err
	}
	_, res, err := s.fileLocal(ctx, e, tasks, false, true, who)
	return res, err
}

// TelegramProjects are the projects Telegram offers on its "Change project" buttons.
func (c *Catalogue) TelegramProjects(pol restrict.Policy) []ProjectOption {
	var out []ProjectOption
	for _, e := range c.Entries {
		if telegramOffers(pol, e) {
			out = append(out, ProjectOption{ID: e.ID, Name: e.Name, Where: e.Where})
		}
	}
	return out
}

// AcquireForTest takes one model slot (tests of the busy path in other packages).
func (s *Service) AcquireForTest() (release func(), ok bool) { return s.acquireModel() }
