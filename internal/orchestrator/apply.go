package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/satellite"
)

// Actions of a Choice.
const (
	ActionFile    = "file"
	ActionFileRun = "file_run"
	ActionCreate  = "create"
	ActionDismiss = "dismiss"
	// ActionInvestigate starts the proposed read-only investigation run (T-67).
	ActionInvestigate = "investigate"
)

// Choice is what the owner clicked on a card.
type Choice struct {
	Action string `json:"action"`
	// ProjectID overrides the proposal's project (the card's picker).
	ProjectID string `json:"project_id,omitempty"`
	// Titles are the task titles as edited on the card (same count as the
	// proposal's tasks); empty keeps the proposed ones.
	Titles []string `json:"titles,omitempty"`
	// Name is the new project's name as edited (ActionCreate).
	Name string `json:"name,omitempty"`
	// Held marks a filing from Telegram: the tasks are #held (the dispatcher never starts them on
	// its own) unless the autostart switch is on and the project and the task allow it (see
	// release). It refuses ActionFileRun and a project Telegram does not offer.
	Held bool `json:"-"`
	// risk is what Apply read from the conversation of a Held filing (see threadRisk).
	risk []string
}

// Apply acts on the proposal of message id after the owner's click: it files the
// tasks, files and starts the first, creates the project, or dismisses. who is
// The owner's verified identity for the audit event. A failure that changed
// nothing leaves the card actionable (the error is returned); a proposal that
// was acted on cannot be acted on again.
func (s *Service) Apply(ctx context.Context, id int64, c Choice, who string) (Message, error) {
	if c.Action == ActionInvestigate {
		// Not under applyMu: waiting for the dispatcher to admit the run must not hold up other
		// cards. The claim in the database keeps a card from being started twice.
		return s.applyInvestigateCard(ctx, id, c, who)
	}
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	m, err := s.Get(id)
	if err != nil {
		return Message{}, err
	}
	// A card stuck in "applying" (the server stopped mid-way) can only be dismissed: filing it again
	// could duplicate what was already filed.
	if m.Role != "assistant" || m.Proposal == nil || (m.State != StateProposed && (m.State != StateApplying || c.Action != ActionDismiss)) {
		return Message{}, ErrNotProposed
	}
	prop := *m.Proposal
	if _, starting := s.invClaims.Load(id); starting && c.Action == ActionDismiss {
		return Message{}, fmt.Errorf("%w: the investigation is being started; wait for its outcome", ErrNotProposed)
	}
	switch c.Action {
	case ActionDismiss:
		if err := s.setOutcome(id, StateDismissed, Result{Message: "Dismissed."}); err != nil {
			return Message{}, err
		}
		_ = events.Record(s.DB, "backlog", prop.ProjectID, fmt.Sprintf("Ask: proposal dismissed by %s", who))
	case ActionFile, ActionFileRun, ActionCreate:
		// The card is claimed in the database before anything is filed: filing writes BACKLOG.md,
		// which no transaction can cover, so a second click, a second tab or a retry after a failed
		// bookkeeping write finds the card taken and files nothing again.
		if err := s.claim(id); err != nil {
			return Message{}, err
		}
		if c.Held {
			c.risk = s.threadRisk(m.Thread, m.ID) // read again here: a card stored before the scan existed carries nothing
		}
		var state string
		var res Result
		var err error
		if c.Action == ActionCreate {
			state = StateFiled
			res, err = s.applyCreate(ctx, prop, c, who)
		} else {
			state, res, err = s.applyFile(ctx, prop, c, who)
		}
		if err != nil {
			s.unclaim(id) // nothing was filed: the card can be tried again
			return Message{}, err
		}
		if err := s.storeOutcome(id, state, res); err != nil {
			return Message{}, err
		}
	default:
		return Message{}, fmt.Errorf("%w: unknown action %q", ErrInvalid, c.Action)
	}
	return s.Get(id)
}

// storeOutcome writes the result of a filing that happened, retrying briefly: the card must not be
// left claimed with its result lost if the database hiccuped once.
func (s *Service) storeOutcome(id int64, state string, res Result) error {
	var err error
	for i := 0; i < 3; i++ {
		if err = s.setOutcome(id, state, res); err == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("the tasks were filed, but the card could not be updated (check the Board): %w", err)
}

// editedTasks applies the card's edited titles to the proposal's tasks.
func editedTasks(prop Proposal, c Choice) ([]Task, error) {
	tasks := append([]Task(nil), prop.Tasks...)
	if len(c.Titles) == 0 {
		return tasks, nil
	}
	if len(c.Titles) != len(tasks) {
		return nil, fmt.Errorf("%w: %d titles for %d tasks", ErrInvalid, len(c.Titles), len(tasks))
	}
	for i, t := range c.Titles {
		if tasks[i].Title = cleanTitle(t); tasks[i].Title == "" {
			return nil, fmt.Errorf("%w: task %d has no title", ErrInvalid, i+1)
		}
	}
	return tasks, nil
}

func (s *Service) contextNote(held bool) string {
	if held {
		return s.telegramNote(false)
	}
	return "from Ask, " + s.now().Format(time.DateOnly)
}

// telegramNote is the Context of a task filed from Telegram; auto says it was left without #held
// under the autostart switch.
func (s *Service) telegramNote(auto bool) string {
	day := s.now().Format(time.DateOnly)
	if auto {
		return "from Telegram, " + day + "; autostart on: the dispatcher may start it"
	}
	return "from Telegram, " + day + "; held: press Run in the browser"
}

// noteFor is the Context of a task of a filing: telegram says where it came from.
func (s *Service) noteFor(telegram, auto bool) string {
	if telegram {
		return s.telegramNote(auto)
	}
	return s.contextNote(false)
}

// bodyLines renders a task body as quoted lines (see cleanBody).
func bodyLines(body string) []string {
	return backlog.QuoteBody(strings.Split(body, "\n"), MaxBodyLines, MaxTaskBody)
}

func (s *Service) applyFile(ctx context.Context, prop Proposal, c Choice, who string) (string, Result, error) {
	if prop.NewProject != nil {
		return "", Result{}, fmt.Errorf("%w: this proposal creates a project; use Create", ErrInvalid)
	}
	tasks, err := editedTasks(prop, c)
	if err != nil {
		return "", Result{}, err
	}
	// The language of Baton's refusals follows the proposal's (the model wrote it in the owner's).
	langTexts := []string{prop.Reply}
	for _, t := range tasks {
		langTexts = append(langTexts, t.Title)
	}
	l := DetectLang(langTexts...)
	if len(tasks) == 0 {
		return "", Result{}, fmt.Errorf("%w: %s", ErrInvalid, l.Tr("nothing to file", "není co zapsat"))
	}
	projectID := prop.ProjectID
	if c.ProjectID != "" {
		projectID = c.ProjectID
	}
	if projectID == "" {
		return "", Result{}, fmt.Errorf("%w: %s", ErrInvalid, l.Tr("pick a project", "vyber projekt"))
	}
	cat, err := s.Catalogue()
	if err != nil {
		return "", Result{}, err
	}
	e, ok := cat.Get(projectID)
	if ok && c.Held && s.Cfg.IsWork(e.Profile) {
		ok = false // from Telegram a work project is as unknown as a name that does not exist
	}
	unknown := l.Tr("unknown or unwritable project", "neznámý projekt, nebo se do něj nedá zapisovat")
	if !ok {
		return "", Result{}, fmt.Errorf("%w: %s", ErrInvalid, unknown)
	}
	run := c.Action == ActionFileRun
	if c.Held && (run || !telegramOffers(s.Cfg.Policy(), e)) {
		return "", Result{}, fmt.Errorf("%w: %s", ErrNotFromHere, telegramRefusal(s.Cfg.Policy(), e, l, unknown))
	}
	if c.Held {
		for i := range tasks {
			tasks[i] = withRisk(tasks[i], c.risk)
		}
	}
	if e.Mac {
		return s.fileMac(e, tasks, run, c.Held, who)
	}
	return s.fileLocal(ctx, e, tasks, run, c.Held, who)
}

// fileLocal adds the tasks to a server project through actions.Add, the code
// of POST /api/items, and starts the first one for "File and run". telegram marks a filing from
// Telegram: each task is #held unless release lets the dispatcher start it.
func (s *Service) fileLocal(ctx context.Context, e Entry, tasks []Task, run, telegram bool, who string) (string, Result, error) {
	p, err := projects.Get(s.DB, e.ID)
	if err != nil {
		return "", Result{}, err
	}
	if p.Track != projects.TrackTracked {
		return "", Result{}, fmt.Errorf("%w: %s is not tracked", ErrInvalid, p.Name)
	}
	var res Result
	prev := ""
	var failure error
	var outcomes []string
	for _, t := range tasks {
		auto, outcome := false, ""
		if telegram {
			auto, outcome = s.release(e, t)
		}
		it := backlog.Item{Kind: backlog.KindTask, Title: t.Title, Status: backlog.Ready, Owner: "agent", Size: t.Size,
			Notes: []backlog.Note{{Key: backlog.KeyContext, Text: s.noteFor(telegram, auto)}}}
		if telegram && !auto {
			it.Tags = append(it.Tags, backlog.TagHeld)
		}
		if telegram {
			it.Tags = append(it.Tags, t.RiskTags...) // real tags: the dispatcher's own skip holds after Run removes #held
		}
		if t.AfterPrevious && prev != "" {
			it.Body = append(it.Body, "After "+prev)
		}
		it.Body = append(it.Body, bodyLines(t.Body)...)
		added, err := s.add(p, it)
		if err != nil {
			failure = err
			break
		}
		prev = added.ID
		outcomes = append(outcomes, outcome)
		res.Items = append(res.Items, ItemRef{ProjectID: p.ID, Project: p.Name, ID: added.ID, Title: added.Title})
	}
	if len(res.Items) == 0 {
		return "", Result{}, failure
	}
	state := StateFiled
	res.Message = fmt.Sprintf("Filed %d task(s) in %s.", len(res.Items), p.Name)
	if telegram {
		res.Start = summarize(outcomes)
		res.Message = telegramFiled(len(res.Items), p.Name, res.Start)
	}
	if failure != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("Only %d of %d were filed: %v", len(res.Items), len(tasks), failure))
	}
	if run {
		first := res.Items[0]
		if s.Run == nil {
			res.Warnings = append(res.Warnings, "Not started: the dispatcher is not running.")
		} else if runID, err := s.Run(ctx, p.ID, first.ID); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("Not started: %v", err))
		} else {
			state, res.RunID = StateStarted, runID
			res.Message = fmt.Sprintf("Filed %d task(s) in %s and started %s.", len(res.Items), p.Name, first.ID)
		}
	}
	src := "Ask"
	if telegram {
		src = "Telegram"
	}
	_ = events.Record(s.DB, "backlog", p.ID, fmt.Sprintf("%s: %s (%s by %s)", src, res.Message, state, who))
	return state, res, nil
}

// telegramFiled is the result line of a filing from Telegram into a server project.
func telegramFiled(n int, project, start string) string {
	switch start {
	case StartAuto:
		return fmt.Sprintf("Filed %d task(s) in %s; the dispatcher may start them on its own.", n, project)
	case StartMixed:
		return fmt.Sprintf("Filed %d task(s) in %s; some start on their own, the rest are held: press Run in the browser.", n, project)
	case StartAgentsHeld:
		return fmt.Sprintf("Filed %d task(s) in %s, held: agents are held on this project; allow them in the browser or press Run.", n, project)
	case StartRisk:
		return fmt.Sprintf("Filed %d task(s) in %s, held: #security and #prod work never starts on its own; press Run in the browser.", n, project)
	}
	return fmt.Sprintf("Filed %d task(s) in %s, held: press Run in the browser.", n, project)
}

// add is the Board's add (POST /api/items): actions.Add appends to the
// project's BACKLOG.md under its lock and records the item_added event.
func (s *Service) add(p projects.Project, it backlog.Item) (backlog.Item, error) {
	d := s.Actions
	d.DB = s.DB
	if d.Now == nil {
		d.Now = s.Now
	}
	return actions.Add(d, p, it)
}

// fileMac queues one add command per task for the satellite that owns the
// project. The Mac assigns the ids, so nothing can be started from here: the
// run is asked for on the Board once the task shows up. telegram marks a filing from Telegram:
// each task is added #held on the Mac unless release lets the Mac's own dispatcher start it.
func (s *Service) fileMac(e Entry, tasks []Task, run, telegram bool, who string) (string, Result, error) {
	if s.Sat == nil {
		return "", Result{}, fmt.Errorf("%w: satellite commands are not available here", ErrUnavailable)
	}
	m, err := satellite.GetMacProject(s.DB, s.Cfg, e.ID)
	if err != nil {
		return "", Result{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if m.TotalsOnly {
		return "", Result{}, fmt.Errorf("%w: %s has uploads off", ErrInvalid, m.Name)
	}
	var res Result
	var failure error
	var outcomes []string
	for _, t := range tasks {
		pl := satellite.CommandPayload{Title: t.Title, Size: t.Size, Body: bodyLines(t.Body), Context: s.noteFor(telegram, false)}
		kind, outcome := satellite.CmdAdd, ""
		if telegram {
			// Always held, whatever the switch says: a Mac has no per-project allow yet. The kind is
			// add_held, never add: a Mac on an older Baton refuses it instead of adding a startable task.
			kind, outcome = satellite.CmdAddHeld, StartMacHeld
			pl.Tags = t.RiskTags
		}
		cid, _, err := s.Sat.QueueCommand(m.Device, m.Key(), kind, pl)
		if err != nil {
			failure = err
			break
		}
		outcomes = append(outcomes, outcome)
		res.Items = append(res.Items, ItemRef{ProjectID: m.ID, Project: m.Name, Title: t.Title, Command: cid})
	}
	if len(res.Items) == 0 {
		return "", Result{}, failure
	}
	res.Message = fmt.Sprintf("Queued %d task(s) for %s (%s).", len(res.Items), m.Name, m.DeviceName)
	if telegram {
		res.Start, res.Where = summarize(outcomes), m.DeviceName
	}
	if !satellite.DeviceOnline(m.LastSeen, s.now(), satellite.OnlineWindow) {
		res.Warnings = append(res.Warnings, m.DeviceName+" is offline: the tasks are added when it is back.")
	}
	if failure != nil {
		res.Warnings = append(res.Warnings, fmt.Sprintf("Only %d of %d were queued: %v", len(res.Items), len(tasks), failure))
	}
	if run {
		res.Warnings = append(res.Warnings, "Not started: run it from the Board once the Mac has added the task.")
	}
	for i, t := range tasks {
		if t.AfterPrevious && i > 0 {
			res.Warnings = append(res.Warnings, "The \"after\" order of the tasks is not kept on the Mac.")
			break
		}
	}
	if telegram {
		_ = events.Record(s.DB, "backlog", m.ID, fmt.Sprintf("Telegram: %s (%s by %s)", res.Message, res.Start, who))
	} else {
		_ = events.Record(s.DB, "backlog", m.ID, fmt.Sprintf("Ask: %s (by %s)", res.Message, who))
	}
	return StateFiled, res, nil
}
