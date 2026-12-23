package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"baton/internal/backlog"
	"baton/internal/breaker"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/satellite"
	"baton/internal/schedule"
	"baton/internal/settings"
	"baton/internal/spending"
)

// itemIDRe is the shape of a task id (T-45).
var itemIDRe = regexp.MustCompile(`^[A-Z]{1,4}-[0-9]{1,6}$`)

// RunFromTelegram is the /run <project> <T-N> command (T-51): start one Ready task of a project
// the autopilot covers. It is authority the owner gave in advance in the browser (a passkey session):
// the project's agents are allowed and the autostart switch is on. Anything short of that, a Mac
// project, a work project (answered like a name that does not exist), a task tagged #security or
// #prod, a task that is not Ready, a paused or disabled dispatcher, is refused with the reason and
// nothing starts. The task starts the way the Board's Run does (Service.Run, which removes #held).
// who is the audit identity.
func (s *Service) RunFromTelegram(ctx context.Context, name, itemID, who string, l Lang) (Result, error) {
	refuse := func(en, cs string, a ...any) (Result, error) {
		return Result{}, fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(l.Tr(en, cs), a...))
	}
	full, err := s.Catalogue()
	if err != nil {
		return Result{}, err
	}
	name = strings.TrimSpace(name)
	ch := s.TelegramChannel("")
	e, ok := ch.known(full).ByName(name)
	if !ok || !telegramOffers(ch.Pol, e) {
		return Result{}, fmt.Errorf("%w: %s", ErrInvalid, noProjectText(l, name))
	}
	itemID = strings.ToUpper(strings.TrimSpace(itemID))
	if !itemIDRe.MatchString(itemID) {
		return refuse("use: /run <project> <T-N>", "použij: /run <projekt> <T-N>")
	}
	switch {
	case e.Mac:
		return refuse("%s lives on a Mac; start its tasks there or in the browser.", "%s žije na Macu; úkoly spusť tam nebo v prohlížeči.", e.Name)
	case !s.Cfg.Dispatch.Enabled:
		return refuse("The dispatcher is off.", "Dispečer je vypnutý.")
	case settings.Bool(s.DB, settings.KeyAutopilotOff, false):
		return refuse("Autopilot is stopped (Stop all or /stop); it is resumed in the browser with your passkey.", "Autopilot je zastavený (Stop all nebo /stop); obnoví se v prohlížeči přes passkey.")
	case settings.Bool(s.DB, settings.KeyDrain, false):
		return refuse("Baton is draining for a deploy: nothing new starts until it is over. Try again in a few minutes.", "Baton se vyprazdňuje kvůli nasazení: nic nového se nespustí, dokud neskončí. Zkus to za pár minut.")
	case (&breaker.Service{DB: s.DB}).Tripped():
		return refuse("The circuit breaker is tripped (the engine or the runner keeps failing): nothing starts on its own. Send /resume to reset it once the problem is fixed, or let Baton probe and resume by itself.", "Jistič je rozpojený (engine nebo runner opakovaně selhává): nic se samo nespustí. Až problém zmizí, pošli /resume, nebo nech Baton, ať to sám otestuje a naváže.")
	case settings.Bool(s.DB, settings.KeyDispatchPaused, false):
		return refuse("Baton is paused; send /resume (if the pause came from here) or resume in the browser.", "Baton je pozastavený; pošli /resume (pokud pauza přišla odsud) nebo pokračuj v prohlížeči.")
	case !s.TelegramAutostart():
		return refuse("Autopilot is off: turn it on in the browser (Autopilot page, passkey).", "Autopilot je vypnutý: zapni ho v prohlížeči (stránka Autopilot, passkey).")
	case satellite.AgentsHeld(s.DB, e.ID):
		return refuse("Agents are held on %s: allow them on the Autopilot or Projects page first.", "Agenti jsou u %s pozastaveni: nejdřív je povol na stránce Autopilot nebo Projects.", e.Name)
	}
	if s.Run == nil {
		return refuse("The dispatcher is not running.", "Dispečer neběží.")
	}
	p, err := projects.Get(s.DB, e.ID)
	if err != nil {
		return Result{}, err
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	if err != nil {
		return Result{}, err
	}
	it := doc.Find(itemID)
	if it == nil || it.Kind != backlog.KindTask {
		return refuse("%s has no task %s.", "%s nemá úkol %s.", e.Name, itemID)
	}
	if it.Status != backlog.Ready {
		return refuse("%s is %s, not Ready; only a Ready task starts from here.", "%s je ve stavu %s, ne Ready; odsud se spouští jen úkol ve stavu Ready.", itemID, it.Status.Title())
	}
	for _, t := range it.Tags {
		if lt := strings.ToLower(t); lt == "security" || lt == "prod" || backlog.IsNeedsTag(lt) {
			return refuse("%s is tagged #%s: that never starts without you in the browser.", "%s má tag #%s: bez tebe v prohlížeči se nikdy nespustí.", itemID, lt)
		}
	}
	// A start time is the owner's "not before": only his Run in the browser overrides it.
	if loc := spending.Location(s.DB, s.Cfg); it.StartsLater(s.now(), loc) {
		// Only a time read back is repeated: an unreadable note is free text and stays in Baton.
		at, ok := it.StartTime(loc)
		if !ok {
			return refuse("%s is scheduled, but its start time cannot be read; fix it or start it in the browser.", "%s je naplánovaný, ale čas startu nejde přečíst; oprav ho, nebo úkol spusť v prohlížeči.", itemID)
		}
		return refuse("%s is scheduled to start at %s; start it in the browser if you want it now.", "%s je naplánovaný na %s; pokud ho chceš hned, spusť ho v prohlížeči.", itemID, at.Format(schedule.Layout))
	}
	// The owner's own Run may exceed the caps; a start from Telegram is the dispatcher's kind of start
	// (authority given in advance) and keeps to them.
	if total, inProject := s.runningRuns(p.ID); total >= s.Cfg.Dispatch.Concurrency || inProject >= s.Cfg.Dispatch.PerProject {
		return refuse("Too many runs are going (%d now, %d in %s); try again when one has finished.", "Běží příliš mnoho běhů (%d celkem, %d v %s); zkus to znovu, až jeden skončí.", total, inProject, p.Name)
	}
	runID, err := s.Run(ctx, p.ID, it.ID)
	if err != nil {
		if errors.Is(err, ErrInvalid) {
			return Result{}, err
		}
		return refuse("Not started: %s", "Nespuštěno: %s", clip(oneLine(err.Error()), 200))
	}
	_ = events.Record(s.DB, "telegram", p.ID, fmt.Sprintf("/run %s started by %s (run %s)", it.ID, who, runID))
	return Result{RunID: runID, Items: []ItemRef{{ProjectID: p.ID, Project: p.Name, ID: it.ID}},
		Message: fmt.Sprintf(l.Tr("Started %s in %s (run %s).", "Spuštěno %s v projektu %s (běh %s)."), it.ID, p.Name, runID)}, nil
}

// runningRuns counts the runs going now, in all and in one project (what the dispatcher's caps count).
func (s *Service) runningRuns(projectID string) (total, inProject int) {
	rows, err := s.DB.Query(`SELECT project_id FROM runs WHERE state = 'running'`)
	if err != nil {
		return 1 << 30, 1 << 30 // cannot tell: nothing starts
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if rows.Scan(&id) != nil {
			return 1 << 30, 1 << 30
		}
		total++
		if id == projectID {
			inProject++
		}
	}
	if rows.Err() != nil {
		return 1 << 30, 1 << 30
	}
	return total, inProject
}
