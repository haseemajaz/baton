package orchestrator

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"baton/internal/satellite"
	"baton/internal/settings"
)

// Autostart is the switch "Tasks from Telegram may start on their own" (T-43). It is the owner's
// authority to run work, given in advance from a browser session signed in with a passkey; it is
// off until he turns it on. With it on, a task filed from Telegram into a server project whose
// agents are allowed is not #held, and the dispatcher starts it within its own caps. It does not
// reach Mac projects (a Mac has no per-project allow yet: every task filed from Telegram into one
// is held) and it never covers Create project, decisions or merges.

// What happens to a task filed from Telegram (Result.Start).
const (
	// StartHeld: the switch is off; the task waits for Run in the browser.
	StartHeld = "held"
	// StartAuto: the dispatcher starts it on its own.
	StartAuto = "auto"
	// StartAgentsHeld: the switch is on, but this project's agents are held: allow them in the
	// browser first.
	StartAgentsHeld = "agents_held"
	// StartRisk: the conversation names #security or #prod; such work is never started on its own.
	StartRisk = "risk"
	// StartMacHeld: a task for a Mac project is always held, whatever the switch says.
	StartMacHeld = "mac_held"
	// StartMixed: some tasks of the proposal start on their own and some are held.
	StartMixed = "mixed"
)

// TelegramAutostart reports whether the switch is on (default off).
func (s *Service) TelegramAutostart() bool {
	return settings.Bool(s.DB, settings.KeyTelegramAutostart, false)
}

// riskWords are the tags that keep a task from ever starting on its own; they are also written to
// the filed item as real tags, so the dispatcher's own skip holds after #held is removed by Run.
var riskWords = []string{"security", "prod"}

// riskTags returns the risk tags the texts name as a tag ("#security", "#prod", any case, not as
// the start of a longer word such as "#production"), in the order of riskWords. Plain words
// ("security", "production") are not read as tags: too many false positives.
func riskTags(texts ...string) []string {
	found := map[string]bool{}
	for _, t := range texts {
		l := strings.ToLower(t)
		for from := 0; ; {
			j := strings.IndexByte(l[from:], '#')
			if j < 0 {
				break
			}
			j += from
			from = j + 1
			if j > 0 {
				if prev, _ := utf8.DecodeLastRuneInString(l[:j]); !strings.ContainsRune(" \t\n([,;:", prev) {
					continue // "a#prod" is not a tag
				}
			}
			for _, w := range riskWords {
				rest, ok := strings.CutPrefix(l[j+1:], w)
				if !ok {
					continue
				}
				if next, _ := utf8.DecodeRuneInString(rest); rest == "" || (!unicode.IsLetter(next) && !unicode.IsDigit(next) && next != '_' && next != '-') {
					found[w] = true
				}
			}
		}
	}
	var out []string
	for _, w := range riskWords {
		if found[w] {
			out = append(out, w)
		}
	}
	return out
}

// maxThreadScan bounds how many messages of a thread are read for risk tags.
const maxThreadScan = 200

// threadRisk is the risk tags named by the user turns of the Telegram thread since /new (a new
// thread) or the last filed or started card, up to message upTo (0 = all): a task is not made safe by splitting
// the "#prod" from the request across messages.
func (s *Service) threadRisk(thread string, upTo int64) []string {
	ms, err := s.messagesUpTo(thread, upTo, maxThreadScan)
	if err != nil {
		return riskWords // unreadable: assume the worst, the task is held and tagged
	}
	var texts []string
	for i := len(ms) - 1; i >= 0; i-- {
		m := ms[i]
		if m.Role == "assistant" && (m.State == StateFiled || m.State == StateStarted) {
			break // what came before was filed already
		}
		if m.Role == "user" {
			texts = append(texts, m.Text)
		}
	}
	return riskTags(texts...)
}

// withRisk sets the risk tags of a task about to be filed from Telegram: those of the conversation
// (extra) and of the task's own text.
func withRisk(t Task, extra []string) Task {
	tags := riskTags(t.Title, t.Body)
	for _, e := range extra {
		if !slices.Contains(tags, e) {
			tags = append(tags, e)
		}
	}
	t.RiskTags = nil
	for _, w := range riskWords {
		if slices.Contains(tags, w) {
			t.RiskTags = append(t.RiskTags, w)
		}
	}
	return t
}

// release decides whether a task filed from Telegram into e is left without #held, and which of
// the Start* outcomes it is. A server project needs the switch on and its agents allowed; a Mac
// project is always held.
func (s *Service) release(e Entry, t Task) (auto bool, outcome string) {
	switch {
	case e.Mac:
		return false, StartMacHeld
	case !s.TelegramAutostart():
		return false, StartHeld
	case len(t.RiskTags) > 0:
		return false, StartRisk
	case satellite.AgentsHeld(s.DB, e.ID):
		return false, StartAgentsHeld
	}
	return true, StartAuto
}

// summarize folds the outcomes of the tasks of one filing into Result.Start.
func summarize(outcomes []string) string {
	if len(outcomes) == 0 {
		return ""
	}
	first := outcomes[0]
	for _, o := range outcomes[1:] {
		if o != first {
			if first == StartAuto || o == StartAuto {
				return StartMixed
			}
			return first // several reasons for holding: the first one is shown
		}
	}
	return first
}
