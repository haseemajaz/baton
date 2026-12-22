package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"baton/internal/projects"
	"baton/internal/satellite"
	"baton/internal/settings"
)

func (e *env) autostart(on bool) {
	e.t.Helper()
	v := "false"
	if on {
		v = "true"
	}
	if err := settings.Set(e.db, settings.KeyTelegramAutostart, v); err != nil {
		e.t.Fatal(err)
	}
}

// homeOnServer homes a project on the server, with its agents held or allowed.
func (e *env) homeOnServer(p projects.Project, held bool) {
	e.t.Helper()
	v := 0
	if held {
		v = 1
	}
	if _, err := e.db.Exec(`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES (?, 'server', ?)
		ON CONFLICT(project_id) DO UPDATE SET home = 'server', dispatch_hold = excluded.dispatch_hold`, p.ID, v); err != nil {
		e.t.Fatal(err)
	}
}

// TestTelegramAutostartGates: every gate of the switch, for /add (AddHeld) and for a card filed from
// Telegram (ProposeIn + Apply with Held).
func TestTelegramAutostartGates(t *testing.T) {
	tests := []struct {
		name      string
		switchOn  bool
		serverish bool // project homed on the server
		held      bool // its agents are held
		title     string
		wantHeld  bool
		wantStart string
	}{
		{"switch off", false, false, false, "do it", true, StartHeld},
		{"switch off, agents allowed on the server", false, true, false, "do it", true, StartHeld},
		{"switch on, project not homed on the server (fail closed)", true, false, false, "do it", true, StartAgentsHeld},
		{"switch on, agents allowed", true, true, false, "do it", false, StartAuto},
		{"switch on, agents held", true, true, true, "do it", true, StartAgentsHeld},
		{"switch on, #security", true, true, false, "rotate keys #security", true, StartRisk},
		{"switch on, #prod", true, true, false, "deploy now #PROD", true, StartRisk},
		{"switch on, #prod in brackets", true, false, false, "deploy (#prod) now", true, StartRisk},
		{"switch on, #production is not #prod", true, true, false, "write about #production", false, StartAuto},
	}
	for _, tc := range tests {
		for _, via := range []string{"add", "card"} {
			t.Run(tc.name+"/"+via, func(t *testing.T) {
				e := newEnv(t)
				p := e.project("alpha")
				if tc.serverish {
					e.homeOnServer(p, tc.held)
				}
				e.autostart(tc.switchOn)
				var res Result
				var err error
				switch via {
				case "add":
					res, err = e.s.AddHeld(context.Background(), "alpha", tc.title, "telegram:1", LangEN)
				case "card":
					// The model's title has no tag (CleanTitle strips it); the message carries it.
					e.answer(out(p.ID, strings.NewReplacer("#PROD", "", "(#prod)", "", " #security", "").Replace(tc.title)), 0.01)
					x, perr := e.s.ProposeIn(context.Background(), e.s.TelegramChannel(""), "alpha: "+tc.title, "")
					if perr != nil {
						t.Fatal(perr)
					}
					var m Message
					m, err = e.s.Apply(context.Background(), x.Assistant.ID, Choice{Action: ActionFile, Held: true}, "tg")
					if m.Result != nil {
						res = *m.Result
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				items := readItems(t, p)
				if len(items) != 1 {
					t.Fatalf("%d items filed", len(items))
				}
				it := items[0]
				if got := hasTag(it, "held"); got != tc.wantHeld {
					t.Fatalf("#held = %v, want %v (tags %v)", got, tc.wantHeld, it.Tags)
				}
				if it.Owner != "agent" {
					t.Fatalf("owner = %q", it.Owner)
				}
				// a risk tag the message named is a real tag on the item, so the dispatcher's own skip holds
				// after Run removes #held
				for _, tag := range []string{"security", "prod"} {
					if want := tc.wantStart == StartRisk && strings.Contains(strings.ToLower(tc.title), "#"+tag); hasTag(it, tag) != want {
						t.Fatalf("tag %s = %v, want %v (tags %v)", tag, hasTag(it, tag), want, it.Tags)
					}
				}
				if res.Start != tc.wantStart {
					t.Fatalf("Start = %q, want %q (%s)", res.Start, tc.wantStart, res.Message)
				}
				if tc.wantHeld == strings.Contains(res.Message, "the dispatcher may start") {
					t.Fatalf("message %q does not match held = %v", res.Message, tc.wantHeld)
				}
				if len(e.runs) != 0 {
					t.Fatalf("something was started: %v", e.runs)
				}
			})
		}
	}
}

// TestTelegramAutostartNeverRuns: the switch lets the dispatcher start a task; File and run from
// Telegram stays refused, and nothing is run by the filing itself.
func TestTelegramAutostartNeverRuns(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	e.autostart(true)
	e.answer(out(p.ID, "A"), 0.01)
	x, err := e.s.ProposeIn(context.Background(), e.s.TelegramChannel(""), "alpha: a", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Apply(context.Background(), x.Assistant.ID, Choice{Action: ActionFileRun, Held: true}, "tg"); !errors.Is(err, ErrNotFromHere) {
		t.Fatalf("File and run from Telegram = %v", err)
	}
	if len(e.runs) != 0 || len(readItems(t, p)) != 0 {
		t.Fatal("something was filed or started")
	}
}

// TestTelegramFilesIntoMacProject: a private Mac project is filed into through the satellite
// add_held command, never add, and always held: the autostart switch does not reach a Mac project
// (it has no per-project allow yet). A risk tag the message named travels as a real tag.
func TestTelegramFilesIntoMacProject(t *testing.T) {
	tests := []struct {
		name     string
		switchOn bool
		title    string
		wantTags []string
	}{
		{"switch off", false, "Fix the cart", nil},
		{"switch on", true, "Fix the cart", nil},
		{"switch on, #security", true, "Fix auth #security", []string{"security"}},
		{"switch on, #prod and #security", true, "Ship it #prod #security", []string{"security", "prod"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.macProject("d-0123abcd", "shop", "shop", "mac item")
			e.autostart(tc.switchOn)
			res, err := e.s.AddHeld(context.Background(), "shop", tc.title, "telegram:1", LangEN)
			if err != nil {
				t.Fatal(err)
			}
			if len(e.sat.cmds) != 1 || e.sat.cmds[0].kind != satellite.CmdAddHeld || len(e.runs) != 0 {
				t.Fatalf("commands %+v, runs %v", e.sat.cmds, e.runs)
			}
			var pl satellite.CommandPayload
			if err := json.Unmarshal(e.sat.cmds[0].payload, &pl); err != nil {
				t.Fatal(err)
			}
			if pl.Title == "" || strings.Contains(pl.Title, "#") || !slices.Equal(pl.Tags, tc.wantTags) || !strings.Contains(pl.Context, "from Telegram") {
				t.Fatalf("payload %+v, want tags %v", pl, tc.wantTags)
			}
			if res.Start != StartMacHeld || res.Where == "" || len(res.Items) != 1 || res.Items[0].Command == "" || !strings.Contains(res.Message, "Queued") {
				t.Fatalf("result %+v", res)
			}
		})
	}
}

// TestTelegramMacFilingViaCard: the card's File button reaches a Mac project too (Change project).
func TestTelegramMacFilingViaCard(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	mac := e.macProject("d-0123abcd", "shop", "shop", "mac item")
	e.answer(out(p.ID, "A"), 0.01)
	x, err := e.s.ProposeIn(context.Background(), e.s.TelegramChannel(""), "alpha: a", "")
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.s.Apply(context.Background(), x.Assistant.ID, Choice{Action: ActionFile, Held: true, ProjectID: mac}, "tg")
	if err != nil || m.State != StateFiled || len(e.sat.cmds) != 1 || len(readItems(t, p)) != 0 {
		t.Fatalf("%+v %v commands %d", m, err, len(e.sat.cmds))
	}
	if e.sat.cmds[0].kind != satellite.CmdAddHeld {
		t.Fatalf("a Mac filing from Telegram queued %q, want add_held", e.sat.cmds[0].kind)
	}
}

// TestTelegramRefusesYonderWithoutNaming: Yonder projects and pseudonyms are refused for /add, for
// the card's picker and in a message prefix, with the switch on or off; the reply never names them
// and nothing is queued or filed.
func TestTelegramRefusesYonderWithoutNaming(t *testing.T) {
	for _, on := range []bool{false, true} {
		e := newEnv(t)
		e.autostart(on)
		p := e.project("alpha")
		np := e.project("secretproj")
		if _, err := e.db.Exec(`UPDATE projects SET profile = 'yonder' WHERE id = ?`, np.ID); err != nil {
			t.Fatal(err)
		}
		pseudo := e.pseudonym("d-0123abcd", "yonder-7")
		_ = pseudo
		ctx := context.Background()
		// a hidden project, a pseudonym and a name that does not exist get one and the same answer
		var first string
		for _, name := range []string{"secretproj", "yonder-7", "nosuch"} {
			_, err := e.s.AddHeld(ctx, name, "x", "tg", LangEN)
			msg := strings.ReplaceAll(err.Error(), name, "NAME") // only the caller's own typing is echoed, as for any unknown name
			if first == "" {
				first = msg
			}
			if msg != first {
				t.Fatalf("AddHeld(%q) = %q, want the same answer as %q without the name", name, err, first)
			}
		}
		for _, name := range []string{"secretproj", "yonder-7"} {
			if _, err := e.s.AddHeld(ctx, name, "x", "tg", LangEN); !errors.Is(err, ErrInvalid) {
				t.Fatalf("AddHeld(%q) = %v", name, err)
			}
			// a message prefix with such a name goes to the model like any unknown name, unconfirmed
			e.answer(out(""), 0.01)
			x, err := e.s.ProposeIn(ctx, e.s.TelegramChannel(""), name+": do it", "")
			if err != nil {
				t.Fatal(err)
			}
			if x.Assistant.Proposal != nil && x.Assistant.Proposal.ProjectID != "" || strings.Contains(x.Assistant.Text, name) {
				t.Fatalf("%q: %+v", name, x.Assistant)
			}
		}
		// the picker of a card
		e.answer(out(p.ID, "A"), 0.01)
		x, err := e.s.ProposeIn(ctx, e.s.TelegramChannel(""), "alpha: a", "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.Apply(ctx, x.Assistant.ID, Choice{Action: ActionFile, Held: true, ProjectID: np.ID}, "tg"); !errors.Is(err, ErrInvalid) || strings.Contains(err.Error(), "secretproj") {
			t.Fatalf("picker into a Yonder project = %v", err)
		}
		// the catalogue Telegram offers has neither
		for _, o := range func() []ProjectOption { c, _ := e.s.Catalogue(); return c.TelegramProjects(testPol) }() {
			if o.ID == np.ID || strings.Contains(o.Name, "yonder-") {
				t.Fatalf("offered %+v", o)
			}
		}
		if len(e.sat.cmds) != 0 || len(readItems(t, np)) != 0 || len(readItems(t, p)) != 0 {
			t.Fatal("something was queued or filed")
		}
	}
}

// TestRiskTagsAcrossMessages: a #security or #prod named in an earlier turn of the conversation
// (not in the message that carries the task) still holds and tags the task; once something was
// filed, or after /new, the earlier turns no longer count. A card stored without any scan is read
// again when it is filed.
func TestRiskTagsAcrossMessages(t *testing.T) {
	ctx := context.Background()
	for _, via := range []string{"card"} {
		e := newEnv(t)
		p := e.project("alpha")
		e.homeOnServer(p, false)
		e.autostart(true)
		ch := e.s.TelegramChannel("")
		// turn 1 names the risk and gets an answer without a proposal
		e.answer(`{"reply":"Noted.","project_id":null,"new_project":null,"tasks":[],"start":false,"confidence":0.9,"alternatives":[]}`, 0.01)
		if _, err := e.s.ProposeIn(ctx, ch, "the key rotation is a #security matter, careful", ""); err != nil {
			t.Fatal(err)
		}
		file := func(title string) *Result {
			t.Helper()
			switch via {
			case "add":
				res, err := e.s.AddHeld(ctx, "alpha", title, "tg", LangEN)
				if err != nil {
					t.Fatal(err)
				}
				return &res
			}
			e.answer(out(p.ID, title), 0.01)
			x, err := e.s.ProposeIn(ctx, ch, "alpha: "+title, "")
			if err != nil {
				t.Fatal(err)
			}
			m, err := e.s.Apply(ctx, x.Assistant.ID, Choice{Action: ActionFile, Held: true}, "tg")
			if err != nil {
				t.Fatal(err)
			}
			return m.Result
		}
		res := file("rotate the key now")
		it := readItems(t, p)[0]
		if res.Start != StartRisk || !hasTag(it, "held") || !hasTag(it, "security") || hasTag(it, "prod") {
			t.Fatalf("%s: turn-1 risk lost: start %q tags %v", via, res.Start, it.Tags)
		}
		// Run removes #held; #security stays, so the dispatcher still skips it
		// (the next filing, after a filing, is not affected by the earlier turn)
		res = file("write the docs")
		if len(readItems(t, p)) != 2 {
			t.Fatalf("%s: second task not filed", via)
		}
		// after a filing (a card's or an /add) the earlier turns no longer count
		if res.Start != StartAuto {
			t.Fatalf("%s: after a filing the risk is still applied: %+v", via, res)
		}
		// a new conversation starts clean
		e.s.ClearTelegram()
		if res := file("write more docs"); res.Start != StartAuto {
			t.Fatalf("%s: after /new: %+v", via, res)
		}
	}
}

func TestRiskTags(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"fix it", nil},
		{"fix it #security", []string{"security"}},
		{"Deploy #PROD now", []string{"prod"}},
		{"(#prod) and #security.", []string{"security", "prod"}},
		{"#production notes", nil},
		{"#security-audit", nil},
		{"a#prod", nil},
		{"security and production", nil},
		{"#prod#security", []string{"prod"}},
		{"x\n#prod", []string{"prod"}},
	}
	for _, tc := range tests {
		if got := riskTags(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("riskTags(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestThreadRiskIsBoundedByUpTo: a card is read with the messages up to itself only, newest first
// and bounded in the query, never with later turns.
func TestThreadRiskIsBoundedByUpTo(t *testing.T) {
	e := newEnv(t)
	th := e.s.TelegramThread()
	first, _ := e.s.insert(Message{Thread: th, Role: "user", Text: "plain request"})
	if _, err := e.s.insert(Message{Thread: th, Role: "user", Text: "this is #prod work"}); err != nil {
		t.Fatal(err)
	}
	if got := e.s.threadRisk(th, first); len(got) != 0 {
		t.Fatalf("a later turn counted: %v", got)
	}
	if got := e.s.threadRisk(th, 0); len(got) != 1 || got[0] != "prod" {
		t.Fatalf("whole thread: %v", got)
	}
}

// TestAddIsSelfContained: an /add reads only its own title (the conversation's risk words do not
// tag it) and does not end the conversation: a card filed after an /add in between still sees the
// earlier turns.
func TestAddIsSelfContained(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	a := e.project("alpha")
	b := e.project("beta")
	e.homeOnServer(a, false)
	e.homeOnServer(b, false)
	e.autostart(true)
	ch := e.s.TelegramChannel("")
	// card turn that names the risk; the model asks back instead of proposing
	e.answer(`{"reply":"Which project?","project_id":null,"new_project":null,"tasks":[],"start":false,"confidence":0.5,"alternatives":[]}`, 0.01)
	if _, err := e.s.ProposeIn(ctx, ch, "#security alpha token leak", ""); err != nil {
		t.Fatal(err)
	}
	// an /add in between: not tagged by the conversation, started on its own, own title decides
	res, err := e.s.AddHeld(ctx, "beta", "buy milk", "tg", LangEN)
	if err != nil || res.Start != StartAuto {
		t.Fatalf("/add: %+v %v", res, err)
	}
	if it := readItems(t, b)[0]; hasTag(it, "held") || hasTag(it, "security") {
		t.Fatalf("/add took the conversation's risk: %v", it.Tags)
	}
	res, err = e.s.AddHeld(ctx, "beta", "check #prod config", "tg", LangEN)
	if err != nil || res.Start != StartRisk {
		t.Fatalf("/add with its own tag: %+v %v", res, err)
	}
	// the card that follows still carries the earlier turn's risk
	e.answer(out(a.ID, "fix the token leak"), 0.01)
	x, err := e.s.ProposeIn(ctx, ch, "yes, alpha", "")
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.s.Apply(ctx, x.Assistant.ID, Choice{Action: ActionFile, Held: true}, "tg")
	if err != nil {
		t.Fatal(err)
	}
	it := readItems(t, a)[0]
	if m.Result.Start != StartRisk || !hasTag(it, "held") || !hasTag(it, "security") {
		t.Fatalf("the alpha card lost the earlier risk: start %q tags %v", m.Result.Start, it.Tags)
	}
}
