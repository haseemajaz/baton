package telegram

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/satellite"
	"baton/internal/settings"
)

// fakeSat records the commands queued for a satellite.
type fakeSat struct {
	cmds  []satellite.CommandPayload
	kinds []string
}

func (f *fakeSat) QueueCommand(_, _, kind string, payload any) (string, bool, error) {
	b, _ := json.Marshal(payload)
	var pl satellite.CommandPayload
	_ = json.Unmarshal(b, &pl)
	f.cmds = append(f.cmds, pl)
	f.kinds = append(f.kinds, kind)
	return fmt.Sprintf("c-%d", len(f.cmds)), false, nil
}

func (e *env) autostart(on bool) {
	e.t.Helper()
	if err := SetAutostart(e.db, on, "test"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) lastSent() string {
	e.t.Helper()
	sent := e.api.sent()
	if len(sent) == 0 {
		e.t.Fatal("nothing was sent")
	}
	return sent[len(sent)-1]
}

func (e *env) eligible(itemID string) bool {
	e.t.Helper()
	cands, err := dispatch.Eligible(e.db, e.svc.Cfg, e.now)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, c := range cands {
		if c.ItemID == itemID {
			return true
		}
	}
	return false
}

// TestAutostartAdd: /add with the switch off is held; on, it is filed without #held and the
// dispatcher lists it; with the project's agents held, or #security / #prod in the text, it stays
// held and the reply says why.
func TestAutostartAdd(t *testing.T) {
	tests := []struct {
		name      string
		on        bool
		agentHeld bool
		text      string
		wantHeld  bool
		wantReply string
	}{
		{"off", false, false, "/add alpha: fix the door", true, "held. Press Run in the browser"},
		{"on", true, false, "/add alpha: fix the door", false, "may start on its own"},
		{"on, agents held", true, true, "/add alpha: fix the door", true, "agents are held on this project"},
		{"on, #security", true, false, "/add alpha: rotate keys #security", true, "#security and #prod work never starts"},
		{"on, #prod", true, false, "/add alpha: ship it #prod", true, "#security and #prod work never starts"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			p := e.project("alpha")
			// Every server project is homed; its agents are held or allowed (a project without a server home is held).
			hold := 0
			if tc.agentHeld {
				hold = 1
			}
			if _, err := e.db.Exec(`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES (?, 'server', ?)`, p.ID, hold); err != nil {
				t.Fatal(err)
			}
			e.autostart(tc.on)
			e.handle(msg(1, tc.text))
			its := e.items(p)
			if len(its) != 1 {
				t.Fatalf("items = %d (%s)", len(its), e.lastSent())
			}
			it := its[0]
			if got := contains(it.Tags, backlog.TagHeld); got != tc.wantHeld {
				t.Fatalf("#held = %v, want %v", got, tc.wantHeld)
			}
			if it.Owner != "agent" {
				t.Fatalf("owner %q", it.Owner)
			}
			for _, tag := range []string{"security", "prod"} {
				if want := strings.Contains(tc.text, "#"+tag); contains(it.Tags, tag) != want {
					t.Fatalf("tag %s = %v, want %v (tags %v)", tag, contains(it.Tags, tag), want, it.Tags)
				}
			}
			if got := e.eligible(it.ID); got == tc.wantHeld {
				t.Fatalf("eligible for the dispatcher = %v with held = %v", got, tc.wantHeld)
			}
			if !strings.Contains(e.lastSent(), tc.wantReply) {
				t.Fatalf("reply %q, want it to mention %q", e.lastSent(), tc.wantReply)
			}
			if e.agent.calls() != 0 {
				t.Fatal("/add called the model")
			}
		})
	}
}

// TestAutostartCardFile: the File button files without #held when the switch is on and the project
// allows it; the proposal says so.
func TestAutostartCardFile(t *testing.T) {
	for _, on := range []bool{false, true} {
		e := newEnv(t)
		p := e.project("alpha")
		if _, err := e.db.Exec(`INSERT INTO project_home (project_id, home, dispatch_hold) VALUES (?, 'server', 0)`, p.ID); err != nil {
			t.Fatal(err)
		}
		e.autostart(on)
		e.agent.answer(proposal(p.ID, "Add dark mode"), 0.002)
		e.handle(msg(1, "alpha: please add dark mode"))
		card := e.lastSent()
		want := "Filed tasks wait for Run in the browser."
		if on {
			want = "Autostart is on: filed tasks may start on their own where agents are allowed."
		}
		if !strings.Contains(card, want) {
			t.Fatalf("on=%v card %q", on, card)
		}
		e.handle(press(2, "f:"+firstMessageID(t, e)))
		its := e.items(p)
		if len(its) != 1 || contains(its[0].Tags, backlog.TagHeld) != !on || e.eligible(its[0].ID) != on {
			t.Fatalf("on=%v item %+v", on, its)
		}
	}
}

func firstMessageID(t *testing.T, e *env) string {
	t.Helper()
	ms, err := e.svc.Messages(e.svc.TelegramThread(), 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if m.Role == "assistant" && m.Proposal != nil {
			return fmt.Sprint(m.ID)
		}
	}
	t.Fatal("no proposal stored")
	return ""
}

// TestAddMacProject: a private Mac project is filed into through the satellite add_held command,
// always held, with the switch on or off; the reply says it is queued, appears when the Mac is
// online, and that autostart covers server projects only.
func TestAddMacProject(t *testing.T) {
	for _, on := range []bool{false, true} {
		e := newEnv(t)
		sat := &fakeSat{}
		e.svc.Sat = sat
		e.satMac("d-0123abcd", "shop", "shop", "private", true, "T-1", "mac task")
		e.autostart(on)
		e.handle(msg(1, "/add shop: fix the cart #prod"))
		if len(sat.cmds) != 1 || sat.kinds[0] != satellite.CmdAddHeld || sat.cmds[0].Title != "fix the cart" ||
			len(sat.cmds[0].Tags) != 1 || sat.cmds[0].Tags[0] != "prod" {
			t.Fatalf("on=%v commands %+v kinds %v (%s)", on, sat.cmds, sat.kinds, e.lastSent())
		}
		reply := e.lastSent()
		if !strings.Contains(reply, "Queued 1 task(s) for shop") || !strings.Contains(reply, "when the Mac is online") ||
			!strings.Contains(reply, "Held") || !strings.Contains(reply, "server projects only") || strings.Contains(reply, "start on its own") {
			t.Fatalf("on=%v reply %q", on, reply)
		}
	}
}

// TestPickMacProjectWithALongID: the project buttons carry a short key, so a long id stays within
// the 64 bytes of callback data, and the press files into the right (Mac) project, held.
func TestPickMacProjectWithALongID(t *testing.T) {
	e := newEnv(t)
	sat := &fakeSat{}
	e.svc.Sat = sat
	a := e.project("alpha")
	long := "a-project-key-on-the-mac-that-is-long-enough-to-overflow-64b" // 60 characters, the longest a key may be is 64
	if len(long) < 55 {
		t.Fatal("the key must be long enough that device.key overflows 64 bytes with the prefix")
	}
	e.satMac("d-0123abcd", long, "longname", "private", true, "T-1", "x")
	e.autostart(true)
	e.agent.answer(proposal(a.ID, "Do a thing"), 0.001)
	e.handle(msg(1, "do a thing"))
	rows := buttons(t, e.api.of("sendMessage")[0])
	e.handle(press(2, rows[0][1].Data)) // Change project
	edits := e.api.of("editMessageReplyMarkup")
	pick := buttons(t, call{Body: map[string]any{"reply_markup": edits[len(edits)-1].Body["reply_markup"]}})
	var data string
	for _, r := range pick {
		if len(r[0].Data) > 64 {
			t.Fatalf("callback data of %q is %d bytes", r[0].Text, len(r[0].Data))
		}
		if r[0].Text == "longname" {
			data = r[0].Data
		}
	}
	if data == "" || strings.Contains(data, long) {
		t.Fatalf("no short button for the Mac project: %q", data)
	}
	// a key that is no longer offered files nothing
	e.handle(press(3, strings.TrimSuffix(data, data[strings.LastIndex(data, ":")+1:])+"deadbeef"))
	if len(sat.cmds) != 0 || len(e.items(a)) != 0 {
		t.Fatalf("an unknown project key filed something: %+v", sat.cmds)
	}
	e.handle(press(4, data))
	if len(sat.cmds) != 1 || sat.kinds[0] != satellite.CmdAddHeld {
		t.Fatalf("commands %+v kinds %v", sat.cmds, sat.kinds)
	}
}

// TestWorkNeverNamedOrQueued: a work project and a pseudonym are refused from /add and by name
// in a message, with the switch on, without naming the project and without queuing anything.
func TestWorkNeverNamedOrQueued(t *testing.T) {
	e := newEnv(t)
	sat := &fakeSat{}
	e.svc.Sat = sat
	e.satMac("d-0123abcd", "work", "WorkSecretProj", "yonder", true, "T-1", "item")
	e.satTotals("d-0123abcd", "yonder-12", "Secret Real Name")
	e.autostart(true)
	for i, text := range []string{"/add WorkSecretProj: do it", "/add yonder-12: do it"} {
		e.handle(msg(int64(10+i), text))
		got := e.lastSent()
		// only what the owner typed is echoed, exactly as for a name that does not exist
		if strings.Contains(got, "Secret Real Name") || !strings.Contains(got, "no project") {
			t.Errorf("%q answered %q", text, got)
		}
	}
	// a message prefix with a work name goes to the model like any unknown name: no refusal, no echo
	e.agent.answer(`{"reply":"Ok.","project_id":null,"new_project":null,"tasks":[],"start":false,"confidence":0.5,"alternatives":[]}`, 0.01)
	e.handle(msg(20, "WorkSecretProj: do it"))
	if got := e.lastSent(); strings.Contains(got, "WorkSecretProj") || strings.Contains(got, "not available") || e.agent.calls() != 1 {
		t.Errorf("a message naming a work project answered %q (model calls %d)", got, e.agent.calls())
	}
	if len(sat.cmds) != 0 {
		t.Fatalf("queued %+v", sat.cmds)
	}
}

// TestStrangerNeverFilesWithAutostart: with the switch on, an update from another chat or another
// user in the right chat files nothing and is never answered.
func TestStrangerNeverFilesWithAutostart(t *testing.T) {
	e := newEnv(t)
	p := e.project("alpha")
	e.autostart(true)
	otherChat := Update{UpdateID: 1, Message: &Message{MessageID: 1, From: &User{ID: testUser}, Chat: Chat{ID: 999, Type: "private"}, Text: "/add alpha: x"}}
	otherUser := Update{UpdateID: 2, Message: &Message{MessageID: 2, From: &User{ID: 999}, Chat: Chat{ID: testChat, Type: "group"}, Text: "/add alpha: x"}}
	press := Update{UpdateID: 3, CallbackQuery: &Callback{ID: "x", From: User{ID: 999}, Data: "f:1", Message: &Message{Chat: Chat{ID: testChat, Type: "group"}}}}
	for _, u := range []Update{otherChat, otherUser, press} {
		e.handle(u)
	}
	if len(e.items(p)) != 0 || len(e.api.calls) != 0 {
		t.Fatalf("a stranger filed %d items or got %d calls", len(e.items(p)), len(e.api.calls))
	}
	if got := PanelOf(e.db).Ignored; got != 3 {
		t.Fatalf("ignored = %d", got)
	}
}

// TestSetAutostart: the switch defaults off, is stored under the settings key and is audited.
func TestSetAutostart(t *testing.T) {
	e := newEnv(t)
	if AutostartOn(e.db) || PanelOf(e.db).Autostart || e.svc.TelegramAutostart() {
		t.Fatal("autostart is on by default")
	}
	if err := SetAutostart(e.db, true, "alex@example.com"); err != nil {
		t.Fatal(err)
	}
	if !AutostartOn(e.db) || !PanelOf(e.db).Autostart || !e.svc.TelegramAutostart() || settings.Get(e.db, settings.KeyTelegramAutostart, "") != "true" {
		t.Fatal("autostart did not turn on")
	}
	evs, _ := events.List(e.db, time.Time{}, 0)
	found := false
	for _, ev := range evs {
		found = found || (ev.Kind == "telegram" && strings.Contains(ev.Text, "autostart") && strings.Contains(ev.Text, "turned on by alex@example.com"))
	}
	if !found {
		t.Fatalf("no audit event: %+v", evs)
	}
}
