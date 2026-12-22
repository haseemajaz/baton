package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/satellite"
)

// macPlacementEnv is a macEnv plus a private Mac project to move.
type macPlacementEnv struct {
	*macEnv
	priv    string // the private Mac project's server id
	passkey bool   // the browser session signed in with a passkey
	mu      sync.Mutex
	alerts  []string
	alerted chan string // one entry per alert sent (the alert goes out in the background)
}

// sentAlerts is a copy of the alerts sent so far.
func (e *macPlacementEnv) sentAlerts() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.alerts...)
}

// waitAlert waits for the next alert (sent in the background) and returns it.
func (e *macPlacementEnv) waitAlert(t *testing.T) string {
	t.Helper()
	select {
	case a := <-e.alerted:
		return a
	case <-time.After(5 * time.Second):
		t.Fatal("no alert was sent")
		return ""
	}
}

func newMacPlacementEnv(t *testing.T) *macPlacementEnv {
	t.Helper()
	e := newMacEnv(t)
	b, _ := json.Marshal(satellite.ProjectPayload{ProjectID: "odj-1", Name: "timetable", Profile: "private", Home: "mac"})
	storeSat(t, e.s.DB, e.device, satellite.BatchItem{Kind: satellite.KindProject, Payload: b}, e.now)
	if _, err := e.s.DB.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, 'odj-1', '')`, e.device+"/odj-1", e.device); err != nil {
		t.Fatal(err)
	}
	pe := &macPlacementEnv{macEnv: e, priv: satellite.MacProjectID(e.device, "odj-1"), passkey: true}
	e.s.Sat.Passkey = func(*http.Request) bool { return pe.passkey }
	pe.alerted = make(chan string, 10)
	e.s.Alert = func(title, body string) error {
		a := title + ": " + body
		pe.mu.Lock()
		pe.alerts = append(pe.alerts, a)
		pe.mu.Unlock()
		pe.alerted <- a
		return nil
	}
	return pe
}

type queuedAnswer struct {
	Queued  bool            `json:"queued"`
	Command *macCommandJSON `json:"command"`
	Message string          `json:"message"`
	Error   string          `json:"error"`
}

func (e *macPlacementEnv) post(t *testing.T, path, body string, want int) queuedAnswer {
	t.Helper()
	rec := send(t, e.s.Handler(), "POST", path, body, nil)
	var a queuedAnswer
	_ = json.Unmarshal(rec.Body.Bytes(), &a)
	if rec.Code != want {
		t.Fatalf("POST %s %s: %d %s, want %d", path, body, rec.Code, rec.Body, want)
	}
	return a
}

func (e *macPlacementEnv) commands(t *testing.T) []satellite.CommandState {
	t.Helper()
	cmds, err := satellite.Commands(e.s.DB, e.device, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	return cmds
}

// ack plays the Mac: it stores result as the answer to command id.
func (e *macPlacementEnv) ack(t *testing.T, id, result string) {
	t.Helper()
	if _, err := e.s.DB.Exec(`UPDATE sat_commands SET acked = ?, result = ? WHERE id = ?`, e.now.Unix(), result, id); err != nil {
		t.Fatal(err)
	}
}

func (e *macPlacementEnv) command(t *testing.T, project, id string) macCommandJSON {
	t.Helper()
	var v struct {
		Command macCommandJSON `json:"command"`
	}
	rec := send(t, e.s.Handler(), "GET", "/api/projects/"+project+"/home/commands/"+id, "", nil)
	if rec.Code != 200 {
		t.Fatalf("GET command: %d %s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v.Command
}

func TestMacHomeMoveIsTwoCommands(t *testing.T) {
	e := newMacPlacementEnv(t)
	prev := e.post(t, "/api/projects/"+e.priv+"/home/preview", `{}`, 200)
	if !prev.Queued || prev.Command.Kind != satellite.CmdHomePreview || prev.Command.State != "queued" || prev.Command.Waiting {
		t.Fatalf("preview answer = %+v", prev)
	}
	if got := e.command(t, e.priv, prev.Command.ID); got.State != "queued" || got.Preview != nil {
		t.Fatalf("polled before the Mac answered = %+v", got)
	}
	// the Mac reports its preview: the server shows it as the local endpoint would
	rep := satellite.PreviewReport{Project: "timetable", Remote: "", Target: "baton/timetable", Branches: []string{"main"}, Skipped: []string{"baton/T-1"},
		Refusals: []string{}, CanMove: true, Command: "baton home move timetable --yes", Digest: strings.Repeat("ab", 16)}
	b, _ := json.Marshal(rep)
	e.ack(t, prev.Command.ID, satellite.ResultPreview+string(b))
	got := e.command(t, e.priv, prev.Command.ID)
	if got.State != "applied" || got.Preview == nil || got.Preview.Digest != rep.Digest || !got.Preview.CanMove || got.Preview.Target != "baton/timetable" {
		t.Fatalf("answered preview = %+v", got)
	}
	if got.Result != "preview ready" {
		t.Errorf("the list result is not short: %q", got.Result)
	}
	// confirm: the move command carries the digest and nothing else
	mv := e.post(t, "/api/projects/"+e.priv+"/home/move", `{"confirm":true,"preview":"`+rep.Digest+`","create":true}`, 200)
	if !mv.Queued || mv.Command.Kind != satellite.CmdHomeMove {
		t.Fatalf("move answer = %+v", mv)
	}
	c, err := satellite.GetCommand(e.s.DB, mv.Command.ID)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(commandPayload(t, e, mv.Command.ID)), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["preview"] != rep.Digest || raw["create"] != true || raw["item"] != "" || len(raw) != 3 || c.ProjectKey != e.device+"/odj-1" {
		t.Fatalf("move payload = %v key %s", raw, c.ProjectKey)
	}
	out := satellite.MoveOutcome{Key: "baton/timetable", Message: "timetable is now homed on the server as baton/timetable; its backlog is written there", Warnings: []string{"main is not protected"}}
	ob, _ := json.Marshal(out)
	e.ack(t, mv.Command.ID, satellite.ResultMoved+string(ob))
	done := e.command(t, e.priv, mv.Command.ID)
	if done.State != "applied" || done.Move == nil || done.Move.Key != "baton/timetable" || len(done.Move.Warnings) != 1 || done.Result != out.Message {
		t.Fatalf("answered move = %+v", done)
	}
	// a refusal (digest mismatch) is a failed command with the Mac's words
	mv2 := e.post(t, "/api/projects/"+e.priv+"/home/move", `{"confirm":true,"preview":"`+strings.Repeat("cd", 16)+`"}`, 200)
	e.ack(t, mv2.Command.ID, "refused: the project changed since the preview; preview it again and confirm again")
	if f := e.command(t, e.priv, mv2.Command.ID); f.State != "failed" || !strings.Contains(f.Result, "changed since the preview") {
		t.Fatalf("refused move = %+v", f)
	}
	// each queued command left an audit event naming the owner
	var n int
	if err := e.s.DB.QueryRow(`SELECT count(*) FROM events WHERE kind = 'sat_command' AND text LIKE '%owner@example.com%' AND text LIKE '%home%'`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("audit events = %d %v", n, err)
	}
}

func commandPayload(t *testing.T, e *macPlacementEnv, id string) string {
	t.Helper()
	var p string
	if err := e.s.DB.QueryRow(`SELECT payload FROM sat_commands WHERE id = ?`, id).Scan(&p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestMacHomeMoveInputs(t *testing.T) {
	e := newMacPlacementEnv(t)
	for name, body := range map[string]string{
		"no confirm": `{"preview":"` + strings.Repeat("ab", 16) + `"}`,
		"no digest":  `{"confirm":true}`,
		"bad digest": `{"confirm":true,"preview":"../../etc/passwd"}`,
		"short":      `{"confirm":true,"preview":"abc"}`,
		"upper":      `{"confirm":true,"preview":"` + strings.Repeat("AB", 16) + `"}`,
		"not json":   `nope`,
	} {
		rec := send(t, e.s.Handler(), "POST", "/api/projects/"+e.priv+"/home/move", body, nil)
		if rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if n := len(e.commands(t)); n != 0 {
		t.Fatalf("%d commands queued by bad requests", n)
	}
	// a double click on Preview reuses the command that is still waiting
	a := e.post(t, "/api/projects/"+e.priv+"/home/preview", ``, 200)
	b := e.post(t, "/api/projects/"+e.priv+"/home/preview", `{}`, 200)
	if a.Command.ID != b.Command.ID || len(e.commands(t)) != 1 {
		t.Fatalf("preview queued twice: %s %s", a.Command.ID, b.Command.ID)
	}
}

func TestMacUploadOffByName(t *testing.T) {
	e := newMacPlacementEnv(t)
	shop := e.pid // a Yonder project the server knows by name (uploads on)
	a := e.post(t, "/api/projects/"+shop+"/home/upload", `{"on":false}`, 200)
	if !a.Queued || a.Command.Kind != satellite.CmdUpload {
		t.Fatalf("answer = %+v", a)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(commandPayload(t, e, a.Command.ID)), &raw); err != nil || raw["on"] != false || len(raw) != 2 {
		t.Fatalf("payload = %v %v", raw, err)
	}
	e.ack(t, a.Command.ID, "ok: shop: uploads off, only totals leave this Mac")
	if got := e.command(t, shop, a.Command.ID); got.State != "applied" || !strings.Contains(got.Result, "uploads off") {
		t.Fatalf("result = %+v", got)
	}
	// "on" is never queued from the server, nor an upload switch on a private project
	if r := e.post(t, "/api/projects/"+shop+"/home/upload", `{"on":true}`, 409); !strings.Contains(r.Error, "not from the server") {
		t.Errorf("on = %+v", r)
	}
	if r := e.post(t, "/api/projects/"+e.priv+"/home/upload", `{"on":false}`, 409); !strings.Contains(r.Error, "not a work project") {
		t.Errorf("private upload = %+v", r)
	}
	// a Yonder project never moves
	for _, path := range []string{"/home/preview", "/home/move"} {
		if r := e.post(t, "/api/projects/"+shop+path, `{"confirm":true,"preview":"`+strings.Repeat("ab", 16)+`"}`, 409); !strings.Contains(r.Error, "work projects stay on the Mac") {
			t.Errorf("%s = %+v", path, r)
		}
	}
	if n := len(e.commands(t)); n != 1 {
		t.Fatalf("%d commands, want only the upload off", n)
	}
}

// A project the server knows only as yonder-N offers nothing: no command of any placement kind is queued for it.
func TestMacPseudonymHasNoPlacementCommands(t *testing.T) {
	e := newMacPlacementEnv(t)
	tid := satellite.MacProjectID(e.device, "yonder-3")
	for _, c := range []struct{ path, body string }{
		{"/home/upload", `{"on":true}`}, {"/home/upload", `{"on":false}`},
		{"/home/preview", `{}`}, {"/home/move", `{"confirm":true,"preview":"` + strings.Repeat("ab", 16) + `"}`},
	} {
		r := e.post(t, "/api/projects/"+tid+c.path, c.body, 409)
		if !strings.Contains(r.Error, "pseudonym") || !strings.Contains(r.Error, "change it on Mac") {
			t.Errorf("%s %s = %+v", c.path, c.body, r)
		}
	}
	if n := len(e.commands(t)); n != 0 {
		t.Fatalf("%d commands queued for a pseudonym", n)
	}
	// the key itself is refused by the queue too (the server's own guard)
	if _, err := e.s.Sat.CreateCommand(e.device, e.device+"/yonder-3", satellite.CmdUpload, satellite.PlacementPayload{}); err == nil {
		t.Error("CreateCommand queued a command for a pseudonym key")
	}
	row := listProjects(t, e.s)["yonder-3"]
	if row.HomeActions == nil || row.HomeActions.CanMove || row.HomeActions.CanSetUpload {
		t.Errorf("pseudonym row offers %+v", row.HomeActions)
	}
}

func TestMacPlacementOnlyOwnersBrowser(t *testing.T) {
	e := newMacPlacementEnv(t)
	e.s.Identity = func(*http.Request) (string, bool) { return "", false } // a device or service token has no identity
	h := e.s.Handler()
	for _, c := range []struct{ id, path, body string }{
		{e.priv, "/home/preview", `{}`},
		{e.priv, "/home/move", `{"confirm":true,"preview":"` + strings.Repeat("ab", 16) + `"}`},
		{e.pid, "/home/upload", `{"on":false}`},
	} {
		if rec := send(t, h, "POST", "/api/projects/"+c.id+c.path, c.body, nil); rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s", c.path, rec.Code, rec.Body)
		}
	}
	e.s.Identity = func(*http.Request) (string, bool) { return "owner@example.com", true }
	if n := len(e.commands(t)); n != 0 {
		t.Fatalf("%d commands queued without a browser session", n)
	}
	// without the satellite server there is nothing to queue to
	e.s.Sat = nil
	if rec := send(t, e.s.Handler(), "POST", "/api/projects/"+e.priv+"/home/preview", `{}`, nil); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no satellite server: %d", rec.Code)
	}
}

// Moving a project off the Mac needs a passkey session and tells the owner on Telegram; the event is written either way.
func TestMacHomeMoveNeedsPasskeyAndAlerts(t *testing.T) {
	e := newMacPlacementEnv(t)
	digest := strings.Repeat("ab", 16)
	body := `{"confirm":true,"preview":"` + digest + `"}`
	count := func() int {
		var n int
		if err := e.s.DB.QueryRow(`SELECT count(*) FROM events WHERE kind = 'sat_command' AND (text LIKE '%home move queued%' OR text LIKE '%home move from%')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// a TOTP or recovery-code session: refused with a plain message, nothing queued, no alert, an event
	e.passkey = false
	r := e.post(t, "/api/projects/"+e.priv+"/home/move", body, 403)
	if !strings.Contains(r.Error, "passkey") {
		t.Errorf("refusal = %q", r.Error)
	}
	if len(e.commands(t)) != 0 || len(e.sentAlerts()) != 0 || count() != 1 {
		t.Fatalf("after a refused move: %d commands, alerts %v, %d events", len(e.commands(t)), e.sentAlerts(), count())
	}
	// previews change nothing and need no passkey
	e.post(t, "/api/projects/"+e.priv+"/home/preview", `{}`, 200)
	e.post(t, "/api/projects/"+e.pid+"/home/upload", `{"on":false}`, 200)
	time.Sleep(50 * time.Millisecond) // an alert would go out in the background
	if len(e.sentAlerts()) != 0 {
		t.Errorf("a preview or an upload switch alerted: %v", e.sentAlerts())
	}

	// a passkey session queues it and the owner is told which project
	e.passkey = true
	mv := e.post(t, "/api/projects/"+e.priv+"/home/move", body, 200)
	alert := e.waitAlert(t)
	if !mv.Queued || !strings.Contains(alert, "moving timetable from the Mac to the server was requested") {
		t.Fatalf("queued %+v alert %q", mv, alert)
	}
	if count() != 2 {
		t.Errorf("events = %d", count())
	}
	// the alert is no secret leak: no digest, no path
	if strings.Contains(alert, digest) {
		t.Errorf("alert carries the digest: %q", alert)
	}
	// no Passkey check configured at all is a refusal, not a pass
	e.s.Sat.Passkey = nil
	e.post(t, "/api/projects/"+e.priv+"/home/move", `{"confirm":true,"preview":"`+strings.Repeat("cd", 16)+`"}`, 403)
}

// The alert is sent once per new move: a double click reuses the waiting command and sends nothing more; a move the
// queue refuses sends nothing; a slow or failing Telegram never holds the request.
func TestMacHomeMoveAlertOnlyForANewQueuedMove(t *testing.T) {
	e := newMacPlacementEnv(t)
	body := `{"confirm":true,"preview":"` + strings.Repeat("ab", 16) + `"}`
	first := e.post(t, "/api/projects/"+e.priv+"/home/move", body, 200)
	e.waitAlert(t)
	again := e.post(t, "/api/projects/"+e.priv+"/home/move", body, 200) // the double click
	if again.Command.ID != first.Command.ID {
		t.Fatalf("a second click queued another command: %s and %s", first.Command.ID, again.Command.ID)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(e.sentAlerts()); n != 1 {
		t.Fatalf("%d alerts for a double click, want 1: %v", n, e.sentAlerts())
	}

	// the queue refuses (the project's key is gone): no command, no alert
	f := newMacPlacementEnv(t)
	if _, err := f.s.DB.Exec(`DELETE FROM project_keys WHERE key = ?`, f.device+"/odj-1"); err != nil {
		t.Fatal(err)
	}
	rec := send(t, f.s.Handler(), "POST", "/api/projects/"+f.priv+"/home/move", body, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("a refused queue answered %d %s", rec.Code, rec.Body)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(f.sentAlerts()); n != 0 || len(f.commands(t)) != 0 {
		t.Errorf("a move the queue refused sent %d alerts and queued %d commands", n, len(f.commands(t)))
	}

	// a Telegram that hangs does not hold the answer, and one that fails is only logged
	g := newMacPlacementEnv(t)
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	g.s.Alert = func(string, string) error { <-stuck; return errors.New("telegram down") }
	done := make(chan struct{})
	go func() {
		g.post(t, "/api/projects/"+g.priv+"/home/move", body, 200)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the request waited for the alert")
	}
}

// After a move or "stop copying" the Mac withdraws the project's row; the answer to that very command must stay readable.
func TestMacHomeCommandReadableAfterTheProjectIsWithdrawn(t *testing.T) {
	e := newMacPlacementEnv(t)
	mv := e.post(t, "/api/projects/"+e.priv+"/home/move", `{"confirm":true,"preview":"`+strings.Repeat("ab", 16)+`"}`, 200)
	up := e.post(t, "/api/projects/"+e.pid+"/home/upload", `{"on":false}`, 200)
	out, _ := json.Marshal(satellite.MoveOutcome{Key: "baton/timetable", Message: "moved", Warnings: nil})
	e.ack(t, mv.Command.ID, satellite.ResultMoved+string(out))
	e.ack(t, up.Command.ID, "ok: shop: uploads off, only totals leave this Mac")
	// the Mac's next batch no longer lists them: gone from sat_state and from the project list
	if _, err := e.s.DB.Exec(`DELETE FROM sat_state WHERE kind = ? AND key = ?`, satellite.KindProject, "odj-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := listProjects(t, e.s)["timetable"]; ok {
		t.Fatal("the withdrawn project is still listed")
	}
	if got := e.command(t, e.priv, mv.Command.ID); got.State != "applied" || got.Move == nil || got.Move.Key != "baton/timetable" {
		t.Errorf("move answer after withdrawal = %+v", got)
	}
	if got := e.command(t, e.pid, up.Command.ID); got.State != "applied" {
		t.Errorf("upload answer = %+v", got)
	}
	// ...but only for its own project key and device
	if rec := send(t, e.s.Handler(), "GET", "/api/projects/"+e.pid+"/home/commands/"+mv.Command.ID, "", nil); rec.Code != http.StatusNotFound {
		t.Errorf("another project's id read the command: %d", rec.Code)
	}
}

// A move the Mac is working on is "running", not expired, until its run window passes.
func TestMacHomeMoveRunningIsNotExpired(t *testing.T) {
	e := newMacPlacementEnv(t)
	mv := e.post(t, "/api/projects/"+e.priv+"/home/move", `{"confirm":true,"preview":"`+strings.Repeat("ab", 16)+`"}`, 200)
	late := func(d time.Duration) { e.s.Now = func() time.Time { return e.now.Add(d) } }
	late(2 * time.Minute)
	if got := e.command(t, e.priv, mv.Command.ID); got.State != "queued" || got.Running {
		t.Fatalf("waiting = %+v", got)
	}
	// the poll hands it to the Mac
	if _, err := e.s.DB.Exec(`UPDATE sat_commands SET handed = ? WHERE id = ?`, e.now.Add(time.Minute).Unix(), mv.Command.ID); err != nil {
		t.Fatal(err)
	}
	late(25 * time.Minute) // far past the ten minutes a never-taken command gets
	if got := e.command(t, e.priv, mv.Command.ID); got.State != "queued" || !got.Running || got.Waiting {
		t.Fatalf("a move the Mac holds = %+v, want running", got)
	}
	late(satellite.PlacementTTL + satellite.MoveTimeout + 4*time.Minute) // past the Mac's own limits from creation, plus the margin
	if got := e.command(t, e.priv, mv.Command.ID); got.State != "failed" || got.Running || strings.HasPrefix(got.Result, "expired") || !strings.Contains(got.Result, "did not report back") {
		t.Fatalf("a move silent past its timeout = %+v", got)
	}
}

func TestMacPlacementOfflineMac(t *testing.T) {
	e := newMacPlacementEnv(t)
	if _, err := e.s.DB.Exec(`UPDATE devices SET last_seen = ? WHERE id = ?`, e.now.Add(-time.Hour).Unix(), e.device); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ id, path, body string }{
		{e.priv, "/home/preview", `{}`},
		{e.priv, "/home/move", `{"confirm":true,"preview":"` + strings.Repeat("ab", 16) + `"}`},
		{e.pid, "/home/upload", `{"on":false}`},
	} {
		r := e.post(t, "/api/projects/"+c.id+c.path, c.body, 409)
		if !strings.Contains(r.Error, "Mac is offline") || !strings.Contains(r.Error, "try again when it is back") {
			t.Errorf("%s: %q", c.path, r.Error)
		}
	}
	if n := len(e.commands(t)); n != 0 {
		t.Fatalf("%d commands queued for an offline Mac", n)
	}
	// the row says it too, and still lists the controls (the UI disables them)
	row := listProjects(t, e.s)["timetable"]
	if row.HomeActions == nil || !row.HomeActions.CanMove {
		t.Errorf("row = %+v", row)
	}
}

func TestMacPlacementCommandStateGuards(t *testing.T) {
	e := newMacPlacementEnv(t)
	a := e.post(t, "/api/projects/"+e.priv+"/home/preview", `{}`, 200)
	h := e.s.Handler()
	// another project's id, an unknown command and a non-placement command are not found
	dec := e.post(t, "/api/decisions/"+e.pid+"/D-1", `{"answer":"(a) DHL"}`, 200)
	for name, path := range map[string]string{
		"another project": "/api/projects/" + e.pid + "/home/commands/" + a.Command.ID,
		"unknown":         "/api/projects/" + e.priv + "/home/commands/c-nope",
		"a decide":        "/api/projects/" + e.pid + "/home/commands/" + dec.Command.ID,
		"not a mac id":    "/api/projects/nope/home/commands/" + a.Command.ID,
	} {
		if rec := send(t, h, "GET", path, "", nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	// a command the Mac did not take in time shows as expired, not as waiting forever
	e.s.Now = func() time.Time { return e.now.Add(satellite.PlacementTTL + time.Minute) }
	if got := e.command(t, e.priv, a.Command.ID); got.State != "failed" || !strings.HasPrefix(got.Result, "expired") || got.Waiting {
		t.Fatalf("late command = %+v", got)
	}
}

func TestMacHomeActionsInTheList(t *testing.T) {
	e := newMacPlacementEnv(t)
	got := listProjects(t, e.s)
	if ha := got["timetable"].HomeActions; ha == nil || !ha.CanMove || ha.MoveCommand != "baton home move timetable" {
		t.Errorf("private = %+v", ha)
	}
	if ha := got["shop"].HomeActions; ha == nil || ha.CanMove || !ha.CanSetUpload || !ha.Upload || !ha.WorkProfile || ha.MoveNote != "work projects stay on the Mac" {
		t.Errorf("yonder by name = %+v", ha)
	}
	if ha := got["yonder-3"].HomeActions; ha == nil || ha.CanMove || ha.CanSetUpload {
		t.Errorf("pseudonym = %+v", ha)
	}
	e.s.Sat = nil
	if ha := listProjects(t, e.s)["timetable"].HomeActions; ha == nil || ha.CanMove {
		t.Errorf("without the satellite server = %+v", ha)
	}
}
