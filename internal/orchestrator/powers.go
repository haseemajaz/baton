package orchestrator

import (
	"fmt"
	"strings"

	"baton/internal/autopilot"
	"baton/internal/breaker"
	"baton/internal/satellite"
	"baton/internal/settings"
)

// Powers is what the live switches let Baton do from a chat right now. The capability text of the
// prompt is written from it, so the model never claims a power that is off nor denies one that is
// on (T-65: the static text said "it cannot start anything" while autostart was on).
type Powers struct {
	// Autostart is the switch "Tasks from Telegram may start on their own".
	Autostart bool
	// Create is the switch "Telegram may create projects"; CreateLeft how many it may still create today.
	Create     bool
	CreateLeft int
	// Stopped is the autopilot's kill switch (Stop all, /stop).
	Stopped bool
	// Paused, Drain, Breaker and DispatchOff say why nothing new starts now.
	Paused, Drain, Breaker, DispatchOff bool
	// Allowed are the projects the channel may name whose agents are allowed (server projects that
	// are not held); AutoMerge those of them with the autopilot's auto-merge on.
	Allowed, AutoMerge []string
	// Lookup: the model may ask for one lookup per message.
	Lookup bool
	// Investigate: investigation runs are wired here (T-67); InvestigateUSD is one run's cap.
	Investigate    bool
	InvestigateUSD float64
}

// maxPowerNames bounds the project names a capability line lists.
const maxPowerNames = 15

// Powers reads the switches. cat is the channel's catalogue: only its projects are named (on
// Telegram never a work one).
func (s *Service) Powers(cat *Catalogue) Powers {
	pw := Powers{
		Autostart:      s.TelegramAutostart(),
		Create:         s.TelegramCreate(),
		Stopped:        autopilot.Off(s.DB),
		Paused:         settings.Bool(s.DB, settings.KeyDispatchPaused, false),
		Drain:          settings.Bool(s.DB, settings.KeyDrain, false),
		Breaker:        (&breaker.Service{DB: s.DB}).Tripped(),
		DispatchOff:    !s.Cfg.Dispatch.Enabled,
		Lookup:         true,
		Investigate:    s.Investigate != nil,
		InvestigateUSD: s.Cfg.Orchestrator.InvestigateUSD,
	}
	if pw.Create {
		pw.CreateLeft = max(0, TelegramCreateCap(s.DB)-CreatedFromTelegramToday(s.DB, s.Cfg, s.now()))
	}
	auto, err := autopilot.ListProjects(s.DB)
	if err != nil {
		auto = nil // unreadable: nobody is said to have auto-merge (fail closed)
	}
	if cat == nil {
		return pw
	}
	for _, e := range cat.Entries {
		if e.Mac || s.Cfg.IsWork(e.Profile) || satellite.AgentsHeld(s.DB, e.ID) {
			continue
		}
		pw.Allowed = append(pw.Allowed, oneLine(e.Name))
		if p, ok := auto[e.ID]; ok && p.AutoMerge {
			pw.AutoMerge = append(pw.AutoMerge, oneLine(e.Name))
		}
	}
	return pw
}

// stopReason is why nothing new starts on its own now ("" = things may start).
func (p Powers) stopReason() string {
	switch {
	case p.DispatchOff:
		return "the dispatcher is off in the config"
	case p.Stopped:
		return "the autopilot is stopped (kill switch: Stop all or /stop); only the owner resumes it, in the browser with his passkey"
	case p.Drain:
		return "Baton is draining for a deploy"
	case p.Breaker:
		return "the circuit breaker is tripped (the engine or the runner kept failing); /resume resets it"
	case p.Paused:
		return "the dispatcher is paused (/resume undoes a pause made from Telegram; others are resumed in the browser)"
	}
	return ""
}

func names(list []string) string {
	if len(list) == 0 {
		return "none"
	}
	if len(list) > maxPowerNames {
		return strings.Join(list[:maxPowerNames], ", ") + fmt.Sprintf(" and %d more", len(list)-maxPowerNames)
	}
	return strings.Join(list, ", ")
}

// capabilities states what Baton can do from the channel now, from the live switches, and forbids
// promising more. A promise it cannot keep ("I will start T-1 without further instructions") is
// worse than a plain refusal, and so is denying a power that is on.
func capabilities(short bool, p Powers) string {
	var b strings.Builder
	stop := p.stopReason()
	if short {
		b.WriteString("- What Baton can do in this Telegram chat now (from the owner's switches, read just now):\n")
		b.WriteString("  - Answer status questions from the facts block")
		if p.Lookup {
			b.WriteString(", and look one thing up per message (see lookup below)")
		}
		b.WriteString(".\n")
		b.WriteString("  - Propose tasks; the owner files them with a button. ")
		switch {
		case !p.Autostart:
			b.WriteString("A filed task is held (#held) until the owner presses Run in the browser: the switch \"Tasks from Telegram may start on their own\" is off.\n")
		default:
			b.WriteString("The switch \"Tasks from Telegram may start on their own\" is on: a filed task in a server project whose agents are allowed starts on its own (the dispatcher picks it up within its caps")
			if stop != "" {
				b.WriteString(", but nothing starts now: " + stop)
			}
			b.WriteString("). It stays held in a project whose agents are held, in every Mac project, and when the conversation names #security or #prod. Projects whose agents are allowed: " + names(p.Allowed) + ".\n")
			b.WriteString("  - /run <project> <T-N> starts a Ready task of such a project.\n")
		}
		if p.Create {
			fmt.Fprintf(&b, "  - Propose a new project (new_project); the owner presses Create on the card. %d more may be created from Telegram today.\n", p.CreateLeft)
		} else {
			b.WriteString("  - Creating projects from Telegram is off (a switch in the browser); a new project is created in the browser.\n")
		}
		if p.Investigate {
			if p.Autostart && stop == "" {
				fmt.Fprintf(&b, "  - Investigate: a question about a project's code, tests or history that the data and a lookup cannot answer (\"is feature X built in Y\", \"why do the tests fail in Z\") can go to a read-only agent run: set investigate {project_id, question} with tasks [] (not after a lookup). Baton shows it with an Investigate button; nothing runs until the owner taps it. It is offered in a server project whose agents are allowed (never a Mac project, never with #security or #prod), costs up to $%.2f, changes nothing, and its answer comes to this chat in a few minutes. Prefer a lookup when that is enough.\n", p.InvestigateUSD)
			} else {
				b.WriteString("  - Investigations (a read-only agent run that answers a question about a project's code) are not offered on Telegram now; the owner can ask in the browser chat (Ask) and press Investigate there.\n")
			}
		}
		b.WriteString("  - /pause, /resume, /stop (kill switch), /status, /new and /add <project>: <title> work here.\n")
	} else {
		b.WriteString("- What Baton can do in this chat now: propose tasks (the owner files them with a click), propose starting the first filed task (start) and propose a new project (new_project); nothing happens until he clicks")
		if p.Lookup {
			b.WriteString("; look one thing up per message (see lookup below)")
		}
		b.WriteString(".\n")
		if stop != "" {
			b.WriteString("- Nothing starts on its own now: " + stop + ".\n")
		}
		if p.Investigate {
			fmt.Fprintf(&b, "- Investigate: a question about a project's code, tests or history that the data and a lookup cannot answer can go to a read-only agent run: set investigate {project_id, question} with tasks [] (not after a lookup). The owner starts it with the Investigate button; it costs up to $%.2f, changes nothing, never runs for a Mac project, and its answer appears in this chat. Prefer a lookup when that is enough.\n", p.InvestigateUSD)
		}
	}
	if p.Stopped {
		b.WriteString("- Autopilot: stopped; nothing starts or merges on its own.\n")
	} else {
		b.WriteString("- Autopilot: running. Auto-merge (an AI review, then a merge into the base branch) is on for: " + names(p.AutoMerge) + "; every other project's finished runs wait for the owner's review.\n")
	}
	b.WriteString("- Never, whatever the switches say: answer or close a decision, deploy, turn a switch on, merge by hand, or act on a Mac project beyond filing a held task. ")
	b.WriteString("It remembers only the recent turns of this chat and keeps no standing instructions: standing authority comes only from the switches the owner sets in the browser. ")
	b.WriteString("Never promise, offer or agree to anything beyond the above (no \"I will keep doing it\", \"I will check later\"); if the owner asks for more, say plainly what is not possible here and where he can do it (the browser).\n")
	return b.String()
}
