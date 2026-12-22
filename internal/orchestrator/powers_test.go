package orchestrator

import (
	"context"
	"strings"
	"testing"

	"baton/internal/autopilot"
	"baton/internal/projects"
	"baton/internal/settings"
)

// telegramAsk sends a message through the Telegram channel and returns the prompt the model got.
func (e *env) telegramAsk(text string) (Exchange, string) {
	e.t.Helper()
	e.answer(`{"reply":"ok","project_id":null,"new_project":null,"tasks":[],"start":false,"confidence":0.9,"alternatives":[]}`, 0.001)
	x, err := e.s.ProposeIn(context.Background(), e.s.TelegramChannel("Date: today."), text, "")
	if err != nil {
		e.t.Fatal(err)
	}
	return x, e.agent.last()
}

func (e *env) set(key, value string) {
	e.t.Helper()
	if err := settings.Set(e.db, key, value); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) autoMerge(p projects.Project) {
	e.t.Helper()
	if _, err := e.db.Exec(`INSERT INTO autopilot_projects (project_id, auto_merge, enabled_by, enabled_at) VALUES (?, 1, 'alex', 1)`, p.ID); err != nil {
		e.t.Fatal(err)
	}
}

// TestTelegramCapabilitiesFollowSwitches is the regression for a Telegram thread where:
// with autostart, /run and Telegram create on, the bot still said "it cannot start or run anything,
// create projects". The capability text is now written from the switches.
func TestTelegramCapabilitiesFollowSwitches(t *testing.T) {
	e := newEnv(t)
	app := e.project("home-app", "Add login")
	e.homeOnServer(app, false)
	e.autoMerge(app)
	held := e.project("held-one")
	e.homeOnServer(held, true)
	secret := e.project("yonder-tool")
	if _, err := e.db.Exec(`UPDATE projects SET profile = 'yonder' WHERE id = ?`, secret.ID); err != nil {
		t.Fatal(err)
	}
	e.homeOnServer(secret, false)
	e.autoMerge(secret)

	// Everything off: tasks are held, no create, and it says so.
	_, prompt := e.telegramAsk("what can you do?")
	for _, want := range []string{"is off", "held (#held) until the owner presses Run", "Creating projects from Telegram is off", "Auto-merge"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("switches off: prompt lacks %q", want)
		}
	}
	if strings.Contains(prompt, "/run <project> <T-N> starts") {
		t.Error("switches off: /run offered")
	}

	// Autostart and create on: it may say tasks start on their own and projects can be created.
	e.autostart(true)
	e.set("telegram_create", "true")
	e.set("telegram_create_cap", "5")
	_, prompt = e.telegramAsk("what can you do?")
	for _, want := range []string{"starts on its own", "/run <project> <T-N> starts", "5 more may be created", "home-app"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("switches on: prompt lacks %q", want)
		}
	}
	for _, stale := range []string{"cannot start or run anything", "create projects, answer decisions"} {
		if strings.Contains(prompt, stale) {
			t.Errorf("switches on: prompt still has the stale %q", stale)
		}
	}
	if strings.Contains(strings.ToLower(prompt), "yonder-tool") {
		t.Error("a Yonder project was named in the Telegram prompt")
	}
	if strings.Contains(capabilitySection(prompt), "held-one") {
		t.Error("a project with held agents is listed as allowed")
	}

	// The kill switch: nothing starts and it says why.
	if err := autopilot.Stop(e.db, "alex", false); err != nil {
		t.Fatal(err)
	}
	_, prompt = e.telegramAsk("is autopilot running?")
	if !strings.Contains(prompt, "Autopilot: stopped") || !strings.Contains(prompt, "nothing starts now") {
		t.Errorf("stopped autopilot not stated:\n%s", capabilitySection(prompt))
	}
}

// capabilitySection is the part of the prompt between the capability header and the JSON shape.
func capabilitySection(prompt string) string {
	i := strings.Index(prompt, "- What Baton can do")
	j := strings.Index(prompt, "Answer with one JSON object")
	if i < 0 || j < i {
		return ""
	}
	return prompt[i:j]
}

func TestWebCapabilitiesSayWhyNothingStarts(t *testing.T) {
	e := newEnv(t)
	e.project("app")
	e.set(settings.KeyDrain, "true")
	e.answer(out(""), 0.01)
	e.ask("hello", "")
	if p := e.agent.last(); !strings.Contains(p, "draining for a deploy") {
		t.Errorf("drain not stated:\n%s", capabilitySection(p))
	}
}

func TestPowersNames(t *testing.T) {
	var list []string
	for range maxPowerNames + 2 {
		list = append(list, "p")
	}
	if got := names(list); !strings.HasSuffix(got, "and 2 more") {
		t.Errorf("names = %q", got)
	}
	if names(nil) != "none" {
		t.Error("empty list")
	}
}

// T-67: investigations are offered only where they are wired, and on Telegram only while they may
// start from there.
func TestCapabilitiesOfferInvestigations(t *testing.T) {
	for _, c := range []struct {
		name  string
		short bool
		p     Powers
		want  string
		not   string
	}{
		{"not wired", true, Powers{Autostart: true}, "", "Investigate"},
		{"telegram, autostart on", true, Powers{Autostart: true, Investigate: true, InvestigateUSD: 1}, "nothing runs until the owner taps it", "not offered on Telegram"},
		{"telegram, autostart off", true, Powers{Investigate: true, InvestigateUSD: 1}, "not offered on Telegram now", "until the owner taps"},
		{"telegram, kill switch", true, Powers{Autostart: true, Stopped: true, Investigate: true, InvestigateUSD: 1}, "not offered on Telegram now", "until the owner taps"},
		{"browser", false, Powers{Investigate: true, InvestigateUSD: 1.5}, "The owner starts it with the Investigate button; it costs up to $1.50", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := capabilities(c.short, c.p)
			if c.want != "" && !strings.Contains(got, c.want) {
				t.Fatalf("missing %q in:\n%s", c.want, got)
			}
			if c.not != "" && strings.Contains(got, c.not) {
				t.Fatalf("unexpected %q in:\n%s", c.not, got)
			}
		})
	}
}
