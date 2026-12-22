package telegram

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"baton/internal/events"
	"baton/internal/orchestrator"
	"baton/internal/settings"
	"baton/internal/state"
)

// Quiet (T-66): the owner may mute the chat's non-urgent notifications for a while, from Telegram or the
// browser. Muting only reduces what Baton sends, so it needs no passkey. Urgent messages always go
// out: a new decision, the circuit breaker, budget alerts, the kill switch, health alerts (those go
// through other senders that never ask Quieted).

// Quiet limits for /quiet <hours>.
const (
	DefaultQuietHours = 8
	MaxQuietHours     = 72
)

// QuietUntil is when the current quiet ends (zero = not muted, or it ended).
func QuietUntil(db *state.DB) time.Time {
	n := getInt(db, keyQuietUntil)
	if n <= 0 {
		return time.Time{}
	}
	return time.Unix(n, 0)
}

// Quieted reports whether non-urgent notifications are muted at now.
func Quieted(db *state.DB, now time.Time) bool {
	u := QuietUntil(db)
	return !u.IsZero() && now.Before(u)
}

// SetQuiet mutes non-urgent notifications until the given time and audits who did it.
func SetQuiet(db *state.DB, until time.Time, who string) error {
	if err := settings.Set(db, keyQuietUntil, strconv.FormatInt(until.Unix(), 10)); err != nil {
		return fmt.Errorf("telegram: quiet: %w", err)
	}
	_ = events.Record(db, "telegram", "", fmt.Sprintf("notifications muted until %s by %s", until.Format("2006-01-02 15:04"), who))
	return nil
}

// EndQuiet ends a quiet; changed is false when none was set.
func EndQuiet(db *state.DB, who string) (changed bool, err error) {
	if getInt(db, keyQuietUntil) <= 0 {
		return false, nil
	}
	if err := settings.Set(db, keyQuietUntil, "0"); err != nil {
		return false, fmt.Errorf("telegram: quiet: %w", err)
	}
	_ = events.Record(db, "telegram", "", "notifications unmuted by "+who)
	return true, nil
}

// quietText says until when the chat is muted, in the owner's language.
func quietText(until, now time.Time, l orchestrator.Lang) string {
	when := until.Format("15:04")
	if until.YearDay() != now.YearDay() || until.Year() != now.Year() {
		when = until.Format("2.1. 15:04")
	}
	return fmt.Sprintf(l.Tr("Quiet until %s: only decisions and alerts (breaker, budget, kill switch, health) come through; the rest is summed up when it ends. /quiet off ends it.",
		"Ticho do %s: přijdou jen rozhodnutí a výstrahy (jistič, rozpočet, nouzový vypínač, zdraví); zbytek shrnu, až skončí. /quiet off ho ukončí."), when)
}

// quietCommand handles /quiet [hours|off].
func (b *Bot) quietCommand(m *Message, arg string, l orchestrator.Lang, say func(string)) {
	now := b.now()
	by := who(m.From.ID)
	arg = strings.ToLower(strings.TrimSpace(arg))
	usage := fmt.Sprintf(l.Tr("Use: /quiet [hours 1-%d] or /quiet off", "Použij: /quiet [hodiny 1-%d] nebo /quiet off"), MaxQuietHours)
	switch arg {
	case "off", "end", "vyp", "konec":
		changed, err := EndQuiet(b.DB, by)
		switch {
		case err != nil:
			b.log().Warn("telegram: quiet", "err", clip(oneLine(err.Error()), 200))
			say(l.Tr("That did not work; see the Baton logs.", "Nepovedlo se; podívej se do logů Batonu."))
		case changed:
			say(l.Tr("Notifications are back on.", "Upozornění jsou zase zapnutá."))
		default:
			say(l.Tr("Notifications are on; nothing was muted.", "Upozornění jsou zapnutá; nic nebylo ztišeno."))
		}
		return
	}
	hours := DefaultQuietHours
	if arg != "" {
		n, err := strconv.Atoi(strings.TrimSuffix(arg, "h"))
		if err != nil || n < 1 || n > MaxQuietHours {
			say(usage)
			return
		}
		hours = n
	}
	until := now.Add(time.Duration(hours) * time.Hour).Truncate(time.Second)
	if err := SetQuiet(b.DB, until, by); err != nil {
		b.log().Warn("telegram: quiet", "err", clip(oneLine(err.Error()), 200))
		say(l.Tr("That did not work; see the Baton logs.", "Nepovedlo se; podívej se do logů Batonu."))
		return
	}
	say(quietText(until, now, l))
}

// notifyCommand handles /notify (the switches) and /notify <kind> on|off.
func (b *Bot) notifyCommand(m *Message, arg string, l orchestrator.Lang, say func(string)) {
	fields := strings.Fields(strings.ToLower(arg))
	if len(fields) == 0 {
		say(b.notifyList(l))
		return
	}
	usage := l.Tr("Use: /notify <kind> on|off, kinds: ", "Použij: /notify <druh> on|off, druhy: ") + strings.Join(Kinds, ", ")
	if len(fields) != 2 {
		say(usage)
		return
	}
	var on bool
	switch fields[1] {
	case "on", "zap":
		on = true
	case "off", "vyp":
	default:
		say(usage)
		return
	}
	known := false
	for _, k := range Kinds {
		known = known || k == fields[0]
	}
	if !known {
		say(usage)
		return
	}
	if err := SetKindBy(b.DB, fields[0], on, who(m.From.ID)); err != nil {
		b.log().Warn("telegram: notify", "err", clip(oneLine(err.Error()), 200))
		say(l.Tr("That did not work; see the Baton logs.", "Nepovedlo se; podívej se do logů Batonu."))
		return
	}
	say(b.notifyList(l))
}

// notifyList is the switches, one per line, and the quiet state.
func (b *Bot) notifyList(l orchestrator.Lang) string {
	var sb strings.Builder
	sb.WriteString(l.Tr("Notifications:", "Upozornění:"))
	for _, k := range Kinds {
		state := "off"
		if KindOn(b.DB, k) {
			state = "on"
		}
		fmt.Fprintf(&sb, "\n%s: %s (%s)", k, state, KindLabels[k])
	}
	now := b.now()
	if Quieted(b.DB, now) {
		sb.WriteString("\n" + quietText(QuietUntil(b.DB), now, l))
	}
	sb.WriteString(l.Tr("\nChange one with /notify <kind> on|off; mute all but urgent with /quiet.",
		"\nZměníš je příkazem /notify <druh> on|off; vše kromě naléhavého ztišíš příkazem /quiet."))
	return sb.String()
}

// quietCommands wires /quiet and /notify into the command switch; ok is false for other names.
func (b *Bot) quietCommands(_ context.Context, name string, m *Message, arg string, l orchestrator.Lang, say func(string)) bool {
	switch name {
	case "/quiet":
		b.quietCommand(m, arg, l, say)
	case "/notify":
		b.notifyCommand(m, arg, l, say)
	default:
		return false
	}
	return true
}
