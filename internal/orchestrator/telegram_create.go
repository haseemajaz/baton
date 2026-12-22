package orchestrator

import (
	"fmt"
	"strconv"
	"time"

	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/satellite"
	"baton/internal/settings"
	"baton/internal/spending"
	"baton/internal/state"
)

// Telegram may create projects (T-51, item 5). The switch is the owner's authority to make new
// projects from the Telegram card, given in advance from a browser session signed in with a
// passkey; it is off until he turns it on. With it on, the card of a proposed new project gets a
// Create button that runs the same code as the browser's Create project (applyCreate: the same
// name rules, the same refusals of a name, directory or repo that exists, nothing overwritten), at
// most DefaultTelegramCreateCap (configurable) projects a day. A project made this way starts
// held, like every new project, unless the autostart switch is on too: then its agents are allowed
// and its first tasks (except #security and #prod ones) may start on their own. Auto-merge is never
// switched on for it. A work project never reaches this path: a name or text that mentions a restricted term is
// refused with an answer that says nothing about why.

// Limits of the daily cap setting.
const (
	DefaultTelegramCreateCap = 3
	MaxTelegramCreateCap     = 10
)

// The plain answer of a refusal that must not say why (a restricted mention).
const notAvailableEN, notAvailableCS = "That project cannot be created from Telegram.", "Tento projekt se z Telegramu vytvořit nedá."

// TelegramCreateOn reports whether the switch is on (default off).
func TelegramCreateOn(db *state.DB) bool { return settings.Bool(db, settings.KeyTelegramCreate, false) }

// TelegramCreateCap reads the cap setting, default DefaultTelegramCreateCap, bounded.
func TelegramCreateCap(db *state.DB) int {
	n, err := strconv.Atoi(settings.Get(db, settings.KeyTelegramCreateCap, ""))
	if err != nil || n < 1 || n > MaxTelegramCreateCap {
		return DefaultTelegramCreateCap
	}
	return n
}

// CreatedFromTelegramToday counts the projects created from Telegram since the start of today in
// the dispatcher's time zone.
func CreatedFromTelegramToday(db *state.DB, cfg config.Config, now time.Time) int {
	loc := spending.Location(db, cfg)
	y, m, d := now.In(loc).Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, loc)
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM events WHERE kind = 'telegram_create' AND ts >= ?`, start.Unix()).Scan(&n); err != nil {
		return MaxTelegramCreateCap // unreadable: fail closed
	}
	return n
}

// TelegramCreate reports whether the switch is on.
func (s *Service) TelegramCreate() bool { return TelegramCreateOn(s.DB) }

// SetTelegramCreate turns the switch on or off, with the cap when it is turned on (0 keeps it), and
// records who did it. The caller has checked the passkey session for "on" and sends the alert.
func SetTelegramCreate(db *state.DB, on bool, cap int, who string) error {
	if cap < 0 || cap > MaxTelegramCreateCap {
		return fmt.Errorf("%w: the daily cap is 1 to %d", ErrInvalid, MaxTelegramCreateCap)
	}
	if on && cap > 0 {
		if err := settings.Set(db, settings.KeyTelegramCreateCap, strconv.Itoa(cap)); err != nil {
			return err
		}
	}
	if err := settings.Set(db, settings.KeyTelegramCreate, strconv.FormatBool(on)); err != nil {
		return err
	}
	word := map[bool]string{true: "on", false: "off"}[on]
	text := fmt.Sprintf("creating projects from Telegram turned %s by %s", word, who)
	if on {
		text += fmt.Sprintf(" (at most %d a day)", TelegramCreateCap(db))
	}
	_ = events.Record(db, "telegram", "", text)
	return nil
}

// telegramCreateAllowed is every check a Create from Telegram passes before anything is made.
func (s *Service) telegramCreateAllowed(prop Proposal) error {
	np := prop.NewProject
	l := DetectLang(prop.Reply, np.Summary)
	if !s.TelegramCreate() {
		return fmt.Errorf("%w: %s", ErrNotFromHere, l.Tr("Creating projects from Telegram is off. Turn it on in the browser (Autopilot) or use Ask.",
			"Vytváření projektů z Telegramu je vypnuté. Zapni ho v prohlížeči (Autopilot), nebo použij Ask."))
	}
	pol := s.Cfg.Policy()
	if pol.Reserved(np.Name) || pol.Mentions(np.Name) || pol.Mentions(np.Summary) || pol.Mentions(np.BrainFolder) {
		return fmt.Errorf("%w: %s", ErrNotFromHere, l.Tr(notAvailableEN, notAvailableCS))
	}
	for _, t := range prop.Tasks {
		if pol.Mentions(t.Title) || pol.Mentions(t.Body) {
			return fmt.Errorf("%w: %s", ErrNotFromHere, l.Tr(notAvailableEN, notAvailableCS))
		}
	}
	if n, limit := CreatedFromTelegramToday(s.DB, s.Cfg, s.now()), TelegramCreateCap(s.DB); n >= limit {
		return fmt.Errorf("%w: %s", ErrNotFromHere, fmt.Sprintf(l.Tr("Today's limit of %d projects created from Telegram is reached. Use Ask in the browser, or try tomorrow.",
			"Dnešní limit %d projektů vytvořených z Telegramu je vyčerpán. Použij Ask v prohlížeči, nebo to zkus zítra."), limit))
	}
	return nil
}

// finishTelegramCreate completes a project made from Telegram: with the autostart switch on its
// agents are allowed (the two switches together are the owner's advance authority); then the audit
// event that the daily cap counts, and the result's text and Start outcome.
func (s *Service) finishTelegramCreate(res *Result, projectID, name, repo, who string, auto bool) {
	res.Start = StartHeld
	if auto {
		if err := satellite.SetDispatchHold(s.DB, projectID, false); err != nil {
			res.Warnings = append(res.Warnings, "Agents stay held: "+err.Error())
			res.Start = StartAgentsHeld
		} else {
			res.Start = StartAuto
			_ = events.Record(s.DB, "dispatch_hold", projectID, fmt.Sprintf("%s: agents allowed by %s (created from Telegram with the autostart switch on)", name, who))
		}
	}
	_ = events.Record(s.DB, "telegram_create", projectID, fmt.Sprintf("created project %s (repo %s) by %s; %d of %d today", name, repo, who, CreatedFromTelegramToday(s.DB, s.Cfg, s.now())+1, TelegramCreateCap(s.DB)))
	res.Message = fmt.Sprintf("Created project %s with %d task(s).", name, len(res.Items))
}
