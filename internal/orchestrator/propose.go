package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"baton/internal/schedule"
	"baton/internal/spending"
)

// prefixRE reads "<project>: <rest>" at the start of a message.
var prefixRE = regexp.MustCompile(`(?s)^\s*([^\s:][^:\n]{0,60}?)\s*:\s*(\S.*)$`)

// Exchange is a message and the answer to it.
type Exchange struct {
	User, Assistant Message
	// Lang is the language Baton's own texts for this exchange are in (the message's, or the chat's
	// so far when the message has no signal of its own).
	Lang Lang
}

// Propose answers one message of the owner's. projectID (the card's picker, or ""
// ) fixes the project; otherwise a "<project>: " prefix does. It stores both
// messages and never acts: filing, starting and creating wait for Apply.
//
// The model call runs in the caller's goroutine with its own timeout and
// survives the request going away (the answer is still stored). It takes no
// lock the dispatcher uses.
func (s *Service) Propose(ctx context.Context, text, projectID string) (Exchange, error) {
	return s.ProposeIn(ctx, WebChannel, text, projectID)
}

// ProposeIn is Propose for a channel (the browser chat or Telegram): the channel picks the thread,
// the model, the projects on offer and how the prompt asks for the answer.
func (s *Service) ProposeIn(ctx context.Context, ch Channel, text, projectID string) (Exchange, error) {
	text = strings.TrimSpace(stripControl(text))
	if text == "" || utf8.RuneCountInString(text) > MaxMessage {
		return Exchange{}, fmt.Errorf("%w: a message is 1 to %d characters", ErrInvalid, MaxMessage)
	}
	ctx = context.WithoutCancel(ctx)
	full, err := s.Catalogue()
	if err != nil {
		return Exchange{}, err
	}
	cat := ch.catalogue(full)
	known := ch.known(full)
	thread := s.threadFor(ch.threadKey())
	history, err := s.Messages(thread, 12)
	if err != nil {
		return Exchange{}, err
	}
	lang := ch.Lang
	if lang == "" {
		lang = langOf(text, history)
	}

	var fixed *Entry
	body := text
	var refusal string
	if projectID != "" {
		e, ok := cat.Get(projectID)
		if !ok {
			return Exchange{}, fmt.Errorf("%w: unknown or unwritable project", ErrInvalid)
		}
		fixed = &e
	} else if m := prefixRE.FindStringSubmatch(text); m != nil {
		if e, ok := cat.ByName(m[1]); ok {
			fixed, body = &e, strings.TrimSpace(m[2])
		} else if !ch.Short && s.Cfg.Policy().IsPseudonym(strings.TrimSpace(m[1])) {
			refusal = strings.TrimSpace(m[1]) + lang.Tr(" has uploads off: Baton cannot file into it from here. Add the task on the Mac.",
				" má vypnuté nahrávání: Baton do něj odsud nezapíše. Přidej úkol na Macu.")
		} else if e, ok := known.ByName(m[1]); ok && ch.Short {
			// A work project is not in known: a guess at its name is treated like any unknown name.
			refusal = ch.notHere(e, lang, "") // "": nothing to refuse, the message goes on as with any unknown name
		}
	}

	uid, err := s.insert(Message{Thread: thread, Role: "user", Text: text})
	if err != nil {
		return Exchange{}, err
	}
	user, err := s.Get(uid)
	if err != nil {
		return Exchange{}, err
	}

	asst := Message{Thread: thread, Role: "assistant"}
	cmd, isCommand := schedule.ParseCommand(body, s.now(), spending.Location(s.DB, s.Cfg))
	// A model slot and a share of the daily cap are held until the answer (with its cost) is stored.
	var releases []func()
	defer func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}()
	switch {
	case refusal != "":
		asst.Text, asst.Source = refusal, SourceRules
	case isCommand:
		asst.Text, asst.Source = s.command(ch, cmd, cat, fixed, lang), SourceRules
	default:
		why := ""
		if rel, ok := s.acquireModel(); !ok {
			why = lang.Tr("the model is busy", "model je vytížený")
		} else {
			releases = append(releases, rel)
			rel2, ok, rerr := s.reserve()
			releases = append(releases, rel2)
			switch {
			case rerr != nil:
				return Exchange{User: user}, rerr
			case !ok:
				why = fmt.Sprintf(lang.Tr("today's cap of $%.2f is reached", "denní limit $%.2f je vyčerpán"), s.Cfg.Orchestrator.DailyUSD)
			}
		}
		// A second call (the retry after an invalid answer) books its own share of the daily cap, held
		// like the first until the answer and its cost are stored.
		more := func() bool {
			rel, ok, err := s.reserve()
			releases = append(releases, rel)
			return err == nil && ok
		}
		prop, reply, cost, perr := s.decide(ctx, ch, body, fixed, decideCtx{full: known, cat: cat, history: history, lang: lang, skip: why, more: more})
		asst.CostUSD = cost
		switch {
		case prop != nil:
			asst.Proposal, asst.Source = prop, prop.Source
			asst.Text = prop.Reply
			if len(prop.Tasks) > 0 || prop.NewProject != nil {
				asst.State = StateProposed
			}
			if inv := prop.Investigate; inv != nil {
				// Baton, not the model, records what the owner wrote: the agent gets it verbatim.
				inv.Asked, inv.Lang, inv.Telegram = text, lang, ch.Short
				if ch.Short {
					s.offerInvestigation(&asst, thread, cat, lang)
				} else {
					asst.State = StateProposed
				}
			}
		default:
			asst.Text, asst.Source = reply, SourceRules
			if perr != nil && !errors.Is(perr, ErrBadOutput) { // a rejected answer was logged with its reason
				s.log().Warn("orchestrator: model call failed", "err", perr)
			}
		}
	}
	aid, err := s.insert(asst)
	if err != nil {
		return Exchange{User: user}, err
	}
	out, err := s.Get(aid)
	return Exchange{User: user, Assistant: out, Lang: lang}, err
}

// langOf is the language of the message, else of the user's latest earlier message that has a
// signal, else English.
func langOf(text string, history []Message) Lang {
	if l, ok := Detect(text); ok {
		return l
	}
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role != "user" {
			continue
		}
		if l, ok := Detect(history[i].Text); ok {
			return l
		}
	}
	return LangEN
}

// decideCtx is what decide needs besides the message: the projects the channel may know exist (full:
// all of them in the browser; on Telegram those but the work ones, which are treated like names that
// do not exist) and those it offers (cat), the thread so far, the language of Baton's own texts, why the model is skipped ("" =
// it is not) and the way to book a second model call.
type decideCtx struct {
	full, cat *Catalogue
	history   []Message
	lang      Lang
	skip      string
	more      func() bool
}

// telegramExcerpts and telegramExcerptChars bound the brain notes Telegram's prompt carries: fewer and
// shorter than the browser's, as the answer is at most 300 characters.
const (
	telegramExcerpts     = 3
	telegramExcerptChars = 400
)

// decide produces the proposal for body: from the model when it is reachable
// and within its caps, from the rules otherwise. A nil proposal comes with the
// text to show instead. The cost is what the calls spent (0 when none ran).
//
// An answer that fails ParseOutput is logged (its reason, never any text), then the model gets one
// more try with a short note of what was invalid; when that fails as well the reply names the
// reason.
func (s *Service) decide(ctx context.Context, ch Channel, body string, fixed *Entry, d decideCtx) (*Proposal, string, float64, error) {
	oc := s.Cfg.Orchestrator
	cat := d.cat
	if d.skip != "" {
		return s.fallback(ch, body, fixed, cat, d.lang, d.skip, nil)
	}
	in := PromptInput{Message: body, Fixed: fixed, Cat: cat, Today: s.now(), Turns: turns(d.history), Short: ch.Short, Facts: ch.Facts,
		Powers: s.Powers(cat)}
	if ch.Short {
		// A Telegram answer is short: fewer, clipped notes, found from this message and the user's
		// last ones (a follow-up like "look in the brain" carries no topic of its own).
		in.Excerpts = pickNotes(telegramNotes(s.notes()), recentUserText(body, d.history), telegramExcerpts)
		for i := range in.Excerpts {
			in.Excerpts[i].Text = clip(in.Excerpts[i].Text, telegramExcerptChars)
		}
	} else {
		in.Excerpts = pickNotes(s.notes(), body, MaxExcerpts)
	}
	agent := s.Agent
	if agent == nil {
		agent = ClaudeAgent(nil)
	}
	model := oc.Model
	if ch.Model != "" {
		model = ch.Model
	}
	var cost float64
	var p Proposal
	retried, lookedUp := false, false
	for {
		res, err := agent(ctx, model, BuildPrompt(in), oc.PerMessageUSD)
		cost += res.USD
		if err != nil {
			return s.fallback(ch, body, fixed, cat, d.lang, d.lang.Tr("the model could not be reached", "model je nedostupný"), err, cost)
		}
		var perr error
		p, perr = s.parse(res.Text, d, fixed)
		if perr != nil {
			var oe *OutputError
			if !errors.As(perr, &oe) {
				return nil, s.unclearReply(ch, body, d), cost, perr
			}
			// Only the kind and a reason with no quoted value: the message and the model's text stay out of the log.
			s.log().Warn("orchestrator: model answer rejected", "channel", ch.Name, "kind", oe.Kind, "reason", oe.Reason(), "attempt", map[bool]int{false: 1, true: 2}[retried])
			if retried || s.unavailable(oe, d) != nil {
				return nil, s.badOutputReply(ch, oe, body, d, false), cost, perr
			}
			if d.more == nil || !d.more() {
				// The cap leaves no room for a second call: only one ran.
				return nil, s.badOutputReply(ch, oe, body, d, true), cost, perr
			}
			retried = true
			in.Retry = oe.Hint()
			continue
		}
		lk := p.Lookup
		p.Lookup = nil
		if lookedUp {
			// The answer after a lookup was written with repository-controlled text in view (titles,
			// notes, run summaries): it may not propose an investigation.
			p.Investigate = nil
		}
		if lk == nil || lookedUp {
			break // a second lookup is not run: the answer stands as it is
		}
		if d.more == nil || !d.more() {
			break // the cap leaves no room for the second call: the reply written without the lookup stands
		}
		lookedUp = true
		in.Retry = ""
		in.Lookup = &LookupResult{Lookup: *lk, Text: s.lookup(ch, d, *lk)}
	}
	for _, e := range in.Excerpts {
		p.Sources = append(p.Sources, e.Path)
	}
	if ch.Short {
		p.Start = false // nothing is started from Telegram
	}
	return &p, "", cost, nil
}

// parse is ParseOutput plus the checks that need every project: a new project must not take the name
// (or an alias) of an existing one.
func (s *Service) parse(text string, d decideCtx, fixed *Entry) (Proposal, error) {
	p, err := ParseOutput(text, d.cat, fixed, s.Cfg.Policy())
	if err != nil {
		return p, err
	}
	if p.NewProject != nil {
		if _, ok := d.full.ByName(p.NewProject.Name); ok {
			return Proposal{}, badKind(KindExists, p.NewProject.Name, "new_project name is the name of an existing project")
		}
	}
	return p, nil
}

// unavailable is the project the model named when it exists but this channel does not offer it: a
// retry cannot help, the refusal is the answer.
func (s *Service) unavailable(oe *OutputError, d decideCtx) *Entry {
	if oe.Kind != KindUnknownProject && oe.Kind != KindExists {
		return nil
	}
	e, ok := d.full.ByName(oe.Ref)
	if !ok {
		return nil
	}
	if _, offered := d.cat.Get(e.ID); offered {
		return nil
	}
	return &e
}

// badOutputReply is what the owner is told when the model's answer stays unusable: the reason in his
// language, never the model's text. A project the channel does not offer is named only as a refusal
// names it (never a work one). When the reason is only that the model could not tell what to do,
// the reply is the precise question (unclearReply): which project, what task.
func (s *Service) badOutputReply(ch Channel, oe *OutputError, body string, d decideCtx, capped bool) string {
	l := d.lang
	if e := s.unavailable(oe, d); e != nil {
		return ch.notHere(*e, l, couldNotTellText(l, d.cat))
	}
	if capped {
		return l.Tr("The model's answer was not usable, and today's cap leaves no room for a second try. Try again later, or name the project first, like \"project: task\".",
			"Odpověď modelu byla nepoužitelná a denní limit nenechává místo na druhý pokus. Zkus to později, nebo na začátek napiš projekt: \"projekt: úkol\".")
	}
	switch oe.Kind {
	case KindExists:
		if e, ok := d.full.ByName(oe.Ref); ok {
			return fmt.Sprintf(l.Tr("A project named %s already exists. Start the message with \"%s: \" to add the task to it.",
				"Projekt %s už existuje. Začni zprávu \"%s: \" a úkol se přidá do něj."), oneLine(e.Name), oneLine(e.Name))
		}
	case KindBadName, KindReservedName:
		return l.Tr("The model proposed a project name that is not allowed. Say what the project should be called (2 to 40 characters of a-z, 0-9 and -).",
			"Model navrhl nepřípustný název projektu. Napiš, jak se má projekt jmenovat (2 až 40 znaků a-z, 0-9 a -).")
	}
	if threadProject(body, d) != nil {
		return s.unclearReply(ch, body, d)
	}
	switch oe.Kind {
	case KindUnknownProject, KindInconsistent:
		return couldNotTellText(l, d.cat)
	}
	return l.Tr("The model's answer was not usable twice in a row. Try rephrasing, or name the project first, like \"project: task\".",
		"Odpověď modelu byla dvakrát nepoužitelná. Zkus to přeformulovat, nebo na začátek napiš projekt: \"projekt: úkol\".")
}

// unclearReply asks precisely for what was missing when no usable answer came: the project and the
// task. It names the project this message or the recent conversation is about, so a short follow-up
// ("přidej ho", "this feature") gets "Did you mean baton?" instead of "try rephrasing" (T-65).
func (s *Service) unclearReply(ch Channel, body string, d decideCtx) string {
	l := d.lang
	if e := threadProject(body, d); e != nil {
		name := oneLine(e.Name)
		cmd := ""
		if ch.Short {
			cmd = fmt.Sprintf(l.Tr(", or /add %s: <title>", ", nebo /add %s: <název>"), name)
		}
		return fmt.Sprintf(l.Tr("I could not tell what to do with that. Is it about %s? Say what to do, like \"%s: <task>\"%s.",
			"Nepoznal jsem, co s tím udělat. Jde o %s? Napiš, co se má udělat, třeba \"%s: <úkol>\"%s."), name, name, cmd)
	}
	return couldNotTellText(l, d.cat)
}

// threadProject is the offered project this message names, else the one the latest earlier message
// (the owner's or Baton's) names; nil when none does.
func threadProject(body string, d decideCtx) *Entry {
	if d.cat == nil {
		return nil
	}
	if e := nameInText(body, d.cat); e != nil {
		return e
	}
	for i := len(d.history) - 1; i >= 0 && i >= len(d.history)-MaxTurns; i-- {
		if e := nameInText(d.history[i].Text, d.cat); e != nil {
			return e
		}
	}
	return nil
}

func exampleProject(cat *Catalogue) string {
	if cat != nil && len(cat.Entries) > 0 {
		return oneLine(cat.Entries[0].Name)
	}
	return "<project>"
}

// peopleNotes is the vault folder of notes about people: personal data that does not go into a
// Telegram prompt.
const peopleNotes = "01_Context/People/"

// telegramNotes are the notes a Telegram prompt may quote: not the notes about people.
func telegramNotes(notes []noteMeta) []noteMeta {
	out := make([]noteMeta, 0, len(notes))
	for _, n := range notes {
		if !strings.HasPrefix(n.Path, peopleNotes) {
			out = append(out, n)
		}
	}
	return out
}

// recentUserText is the message with the user's last two earlier messages: the words a note is
// picked by.
func recentUserText(body string, history []Message) string {
	out := body
	n := 0
	for i := len(history) - 1; i >= 0 && n < 2; i-- {
		if history[i].Role == "user" {
			out += " " + history[i].Text
			n++
		}
	}
	return out
}

func (s *Service) fallback(ch Channel, body string, fixed *Entry, cat *Catalogue, lang Lang, why string, cause error, usd ...float64) (*Proposal, string, float64, error) {
	var cost float64
	if len(usd) > 0 {
		cost = usd[0]
	}
	if ch.Short {
		// A status question must not turn into "file this as typed" on the phone: say what is wrong.
		return nil, fmt.Sprintf(lang.Tr("The model is not available now (%s). Try again later, or file with /add <project>: <title>.",
			"Model teď není dostupný (%s). Zkus to později, nebo úkol přidej přes /add <projekt>: <název>."), why), cost, cause
	}
	p, reply := rulesProposal(body, fixed, cat, lang, why)
	return p, reply, cost, cause
}

func turns(history []Message) []Turn {
	var out []Turn
	for _, m := range history {
		out = append(out, Turn{Role: m.Role, Text: m.Text, Agent: m.Source == SourceInvestigation})
	}
	return out
}

// rulesProposal is the fallback when the model cannot be used: the message is
// filed as typed, under the project the owner named ("<project>: " or the picker)
// or whose exact name occurs in it as a word. Without either there is no
// proposal and the reply says how to name the project.
func rulesProposal(body string, fixed *Entry, cat *Catalogue, lang Lang, why string) (*Proposal, string) {
	var e *Entry
	switch {
	case fixed != nil:
		e = fixed
	default:
		e = nameInText(body, cat)
	}
	if e == nil {
		example := "<project>"
		if len(cat.Entries) > 0 {
			example = cat.Entries[0].Name
		}
		return nil, fmt.Sprintf(lang.Tr("Baton is not using the model now (%s). Start the message with the project, like \"%s: ...\", or pick one on the card.",
			"Baton teď nepoužívá model (%s). Začni zprávu názvem projektu, třeba \"%s: ...\", nebo ho vyber na kartě."), why, example)
	}
	first, rest, _ := strings.Cut(strings.TrimSpace(body), "\n")
	title := cleanTitle(first)
	if title == "" {
		return nil, lang.Tr("I could not make a task title out of that.", "Z toho se mi nepodařilo udělat název úkolu.")
	}
	p := &Proposal{
		Reply:     fmt.Sprintf(lang.Tr("Filing this as typed under %s (the model is not used: %s).", "Zakládám to tak, jak je napsáno, v projektu %s (model se nepoužívá: %s)."), e.Name, why),
		ProjectID: e.ID, Project: e.Name, Mac: e.Mac, Where: e.Where, Fixed: fixed != nil,
		Tasks:      []Task{{Title: title, Size: "m", Body: strings.Join(cleanBody(rest), "\n")}},
		Confidence: 0.5, Source: SourceRules, Note: why,
	}
	return p, p.Reply
}

// nameInText returns the entry whose name or alias occurs in text as a whole word (case and Czech
// diacritics ignored), the longest one; nil when none does or two of the same length tie.
func nameInText(text string, cat *Catalogue) *Entry {
	lower := fold(text)
	var best *Entry
	bestLen := 0
	tie := false
	for i := range cat.Entries {
		e := &cat.Entries[i]
		for _, n := range append([]string{e.Name}, e.Aliases...) {
			name := fold(n)
			if utf8.RuneCountInString(name) < 3 || !wholeWord(lower, name) {
				continue
			}
			switch {
			case best == nil || len(name) > bestLen:
				best, bestLen, tie = e, len(name), false
			case len(name) == bestLen && e.ID != best.ID:
				tie = true
			}
		}
	}
	if tie {
		return nil
	}
	return best
}

func wholeWord(text, word string) bool {
	re := regexp.MustCompile(`(?:^|[^\pL\pN_-])` + regexp.QuoteMeta(word) + `(?:$|[^\pL\pN_-])`)
	return re.MatchString(text)
}
