package satellite

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"baton/internal/state"
)

// placementMac is a Mac client with a Mover over fake git and a fake server.
type placementMac struct {
	db  *state.DB
	c   *Client
	f   *fakeExec
	srv *fakeHome
	now time.Time
}

func newPlacementMac(t *testing.T) *placementMac {
	t.Helper()
	db := newDB(t)
	f := newFakeExec(t, "main\nfeature\nbaton/T-1\n")
	srv := &fakeHome{}
	now := time.Now()
	c := &Client{DB: db, Now: func() time.Time { return now }, Mover: &Mover{Cfg: testCfg, DB: db, Server: srv, Exec: f.run},
		Apply: func(Command) (string, error) { return "applied", nil }}
	return &placementMac{db: db, c: c, f: f, srv: srv, now: now}
}

func (m *placementMac) cmd(t *testing.T, key, kind string, payload any) Command {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return Command{ID: "c-1", ProjectKey: key, Kind: kind, Payload: b, Created: m.now.Unix()}
}

func yes() *bool { b := true; return &b }
func no() *bool  { b := false; return &b }

func TestUploadCommand(t *testing.T) {
	m := newPlacementMac(t)
	shop := addProject(t, m.db, "shop", "work")
	if err := SetUpload(m.db, testCfg, shop, true); err != nil {
		t.Fatal(err)
	}
	priv := addProject(t, m.db, "gamma", "private")
	key := func(id string) string { return "d-1/" + id }
	up := func(id string, on *bool) string {
		return m.c.decide(bg, m.cmd(t, key(id), CmdUpload, PlacementPayload{On: on}))
	}
	// off by name: the switch is flipped on the Mac and audited
	if got := up(shop.ID, no()); !strings.HasPrefix(got, "ok: shop: uploads off") {
		t.Fatalf("off = %q", got)
	}
	if h, _ := GetHome(m.db, shop.ID); h.Upload {
		t.Fatal("uploads still on")
	}
	var events int
	if err := m.db.QueryRow(`SELECT count(*) FROM events WHERE kind = 'home' AND project_id = ? AND text LIKE '%from the server%'`, shop.ID).Scan(&events); err != nil || events != 1 {
		t.Fatalf("audit events = %d %v", events, err)
	}
	// Uploads are off now. Whatever the command and whichever key (the real local id, as here, or a
	// pseudonym) it gets the one fixed answer, which does not name the project; nothing is switched on.
	const fixed = "refused: uploads are off for this project; answer it on the Mac"
	for name, on := range map[string]*bool{"off again": no(), "on while off": yes()} {
		if got := up(shop.ID, on); got != fixed {
			t.Fatalf("%s = %q, want the fixed refusal", name, got)
		}
	}
	for _, kind := range []string{CmdHomePreview, CmdHomeMove} {
		if got := m.c.decide(bg, m.cmd(t, key(shop.ID), kind, PlacementPayload{})); got != fixed {
			t.Fatalf("%s of a work project with uploads off = %q, want the fixed refusal", kind, got)
		}
	}
	// the defence behind it: applyUpload itself never turns copying on
	if got := m.c.applyUpload(shop, ProjectHome{ProjectID: shop.ID}, PlacementPayload{On: yes()}); !strings.HasPrefix(got, "refused:") {
		t.Fatalf("applyUpload on while off = %q", got)
	}
	if h, _ := GetHome(m.db, shop.ID); h.Upload {
		t.Fatal("a command turned uploads on")
	}
	// on while it already uploads changes nothing
	if err := SetUpload(m.db, testCfg, shop, true); err != nil {
		t.Fatal(err)
	}
	if got := up(shop.ID, yes()); !strings.HasPrefix(got, "ok: shop: uploads are already on") {
		t.Fatalf("on while on = %q", got)
	}
	// strict payloads and projects
	for name, c := range map[string]Command{
		"private project": m.cmd(t, key(priv.ID), CmdUpload, PlacementPayload{On: no()}),
		"no switch":       m.cmd(t, key(shop.ID), CmdUpload, PlacementPayload{}),
		"a name":          m.cmd(t, key(shop.ID), CmdUpload, map[string]any{"item": "", "on": false, "name": "other"}),
		"a path":          m.cmd(t, key(shop.ID), CmdUpload, map[string]any{"item": "", "on": false, "path": "/etc"}),
		"an item":         m.cmd(t, key(shop.ID), CmdUpload, PlacementPayload{Item: "T-1", On: no()}),
		"digest":          m.cmd(t, key(shop.ID), CmdUpload, PlacementPayload{On: no(), Preview: strings.Repeat("a", 32)}),
		"not json":        {ID: "c", ProjectKey: key(shop.ID), Kind: CmdUpload, Payload: json.RawMessage(`[1]`), Created: m.now.Unix()},
		"unknown project": m.cmd(t, key("nope"), CmdUpload, PlacementPayload{On: no()}),
		"pseudonym":       m.cmd(t, key("work-3"), CmdUpload, PlacementPayload{On: no()}),
	} {
		if got := m.c.decide(bg, c); !strings.HasPrefix(got, "refused") {
			t.Errorf("%s: %q, want a refusal", name, got)
		}
	}
	if h, _ := GetHome(m.db, shop.ID); !h.Upload {
		t.Error("a refused command switched uploads")
	}
	// the pseudonym refusal is the one it always was
	if got := m.c.decide(bg, m.cmd(t, key("work-3"), CmdUpload, PlacementPayload{On: yes()})); got != "refused: uploads are off for this project; answer it on the Mac" {
		t.Errorf("pseudonym answer changed: %q", got)
	}
}

func TestUploadCommandExpiresAfterTenMinutes(t *testing.T) {
	m := newPlacementMac(t)
	shop := addProject(t, m.db, "shop", "work")
	if err := SetUpload(m.db, testCfg, shop, true); err != nil {
		t.Fatal(err)
	}
	c := m.cmd(t, "d-1/"+shop.ID, CmdUpload, PlacementPayload{On: no()})
	c.Created = m.now.Add(-PlacementTTL - time.Minute).Unix()
	if got := m.c.decide(bg, c); !strings.HasPrefix(got, "expired") || !strings.Contains(got, "10 minutes") {
		t.Fatalf("stale upload = %q", got)
	}
	if h, _ := GetHome(m.db, shop.ID); !h.Upload {
		t.Error("an expired command was applied")
	}
	// the other kinds keep CommandTTL (30 minutes)
	if (Command{Kind: CmdMerge, Created: m.now.Add(-20 * time.Minute).Unix()}).Expired(m.now) {
		t.Error("a merge expired after 20 minutes")
	}
	if !(Command{Kind: CmdMerge, Created: m.now.Add(-CommandTTL - time.Minute).Unix()}).Expired(m.now) {
		t.Error("a merge stayed valid past CommandTTL")
	}
}

func TestHomePreviewCommand(t *testing.T) {
	m := newPlacementMac(t)
	p := addProject(t, m.db, "gamma", "private")
	got := m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, CmdHomePreview, PlacementPayload{}))
	if !strings.HasPrefix(got, ResultPreview) {
		t.Fatalf("preview = %q", got)
	}
	var rep PreviewReport
	if err := json.Unmarshal([]byte(strings.TrimPrefix(got, ResultPreview)), &rep); err != nil {
		t.Fatal(err)
	}
	want, err := m.c.Mover.Preview(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Digest != PreviewDigest(want) || !rep.CanMove || strings.Join(rep.Branches, ",") != "main,feature" ||
		strings.Join(rep.Skipped, ",") != "baton/T-1" || rep.Project != "gamma" {
		t.Fatalf("report = %+v", rep)
	}
	if rep.Path != "" || strings.Contains(got, p.Path) {
		t.Errorf("the Mac's path leaves it: %q", got)
	}
	// the checkout's path never goes over the wire, not even inside a refusal (the digest still counts it)
	m.f.gitleaks = errors.New("exit status 1")
	got = m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, CmdHomePreview, PlacementPayload{}))
	if strings.Contains(got, p.Path) || !strings.Contains(got, "gitleaks found secrets") {
		t.Fatalf("refusal = %q", got)
	}
	var leaky PreviewReport
	if err := json.Unmarshal([]byte(strings.TrimPrefix(got, ResultPreview)), &leaky); err != nil {
		t.Fatal(err)
	}
	pv, _ := m.c.Mover.Preview(context.Background(), p)
	if leaky.Digest != PreviewDigest(pv) {
		t.Error("the scrubbed preview has another digest than the Mac's own: a move would never match")
	}
	m.f.gitleaks = nil
	// a refusing preview is still a preview, not a failure
	m.f.status = " M main.go\n"
	got = m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, CmdHomePreview, PlacementPayload{}))
	if err := json.Unmarshal([]byte(strings.TrimPrefix(got, ResultPreview)), &rep); err != nil || rep.CanMove || len(rep.Refusals) == 0 {
		t.Fatalf("refusing preview = %q %v", got, err)
	}
	if commandState(1, got) != CommandApplied {
		t.Error("a refusing preview counts as failed")
	}
}

func TestHomeMoveCommand(t *testing.T) {
	t.Run("moves with the previewed digest", func(t *testing.T) {
		m := newPlacementMac(t)
		p := addProject(t, m.db, "gamma", "private")
		pv, _ := m.c.Mover.Preview(context.Background(), p)
		got := m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, CmdHomeMove, PlacementPayload{Preview: PreviewDigest(pv)}))
		if !strings.HasPrefix(got, ResultMoved) {
			t.Fatalf("move = %q", got)
		}
		var out MoveOutcome
		if err := json.Unmarshal([]byte(strings.TrimPrefix(got, ResultMoved)), &out); err != nil || out.Key != "baton/gamma" || !strings.Contains(out.Message, "homed on the server as baton/gamma") {
			t.Fatalf("outcome = %q %v", got, err)
		}
		if h, _ := GetHome(m.db, p.ID); h.Home != HomeServer || h.ForgejoRepo != "baton/gamma" {
			t.Errorf("home = %+v", h)
		}
		if len(m.f.called("push")) != 2 || m.srv.cloned != 1 { // main, then the other branches
			t.Errorf("push %v clone %d", m.f.called("push"), m.srv.cloned)
		}
		// the move is over: another one is refused as server-homed
		if got := m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, CmdHomeMove, PlacementPayload{Preview: PreviewDigest(pv)})); !strings.HasPrefix(got, "refused: gamma is homed on the server") {
			t.Errorf("second move = %q", got)
		}
	})
	t.Run("a changed project is refused and nothing is pushed", func(t *testing.T) {
		m := newPlacementMac(t)
		p := addProject(t, m.db, "gamma", "private")
		pv, _ := m.c.Mover.Preview(context.Background(), p)
		m.f.branches = "main\nfeature\nnew-work\n" // a branch appeared after the preview
		got := m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, CmdHomeMove, PlacementPayload{Preview: PreviewDigest(pv)}))
		if !strings.HasPrefix(got, "refused: the project changed since the preview") {
			t.Fatalf("mismatch = %q", got)
		}
		if len(m.f.called("push")) != 0 || m.srv.ensured != 0 {
			t.Errorf("acted on a stale digest: %v %+v", m.f.calls, m.srv)
		}
		if h, _ := GetHome(m.db, p.ID); h.Home == HomeServer {
			t.Error("homed on the server")
		}
	})
	t.Run("a refused preview cannot be moved", func(t *testing.T) {
		m := newPlacementMac(t)
		p := addProject(t, m.db, "gamma", "private")
		m.f.status = " M x\n"
		pv, _ := m.c.Mover.Preview(context.Background(), p)
		got := m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, CmdHomeMove, PlacementPayload{Preview: PreviewDigest(pv)}))
		if !strings.HasPrefix(got, "refused:") || !strings.Contains(got, "uncommitted changes") {
			t.Fatalf("move = %q", got)
		}
		if len(m.f.called("push")) != 0 {
			t.Error("pushed")
		}
	})
	t.Run("a work project never moves", func(t *testing.T) {
		m := newPlacementMac(t)
		p := addProject(t, m.db, "shop", "work")
		if err := SetUpload(m.db, testCfg, p, true); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{CmdHomePreview, CmdHomeMove} {
			got := m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, kind, PlacementPayload{Preview: strings.Repeat("a", 32)}))
			if kind == CmdHomePreview {
				got = m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, kind, PlacementPayload{}))
			}
			if got != "refused: work projects stay on the Mac" {
				t.Errorf("%s = %q", kind, got)
			}
		}
		if len(m.f.calls) != 0 || m.srv.ensured != 0 {
			t.Errorf("a work move touched git or the server: %v", m.f.calls)
		}
	})
	t.Run("strict inputs", func(t *testing.T) {
		m := newPlacementMac(t)
		p := addProject(t, m.db, "gamma", "private")
		pv, _ := m.c.Mover.Preview(context.Background(), p)
		d := PreviewDigest(pv)
		for name, c := range map[string]Command{
			"no digest":      m.cmd(t, "d-1/"+p.ID, CmdHomeMove, PlacementPayload{}),
			"malformed":      m.cmd(t, "d-1/"+p.ID, CmdHomeMove, PlacementPayload{Preview: "../../x"}),
			"a path":         m.cmd(t, "d-1/"+p.ID, CmdHomeMove, map[string]any{"item": "", "preview": d, "path": "/tmp/elsewhere"}),
			"a repo":         m.cmd(t, "d-1/"+p.ID, CmdHomeMove, map[string]any{"item": "", "preview": d, "repo": "other/x"}),
			"unknown":        m.cmd(t, "d-1/nope", CmdHomeMove, PlacementPayload{Preview: d}),
			"pseudonym":      m.cmd(t, "d-1/work-9", CmdHomeMove, PlacementPayload{Preview: d}),
			"upload switch":  m.cmd(t, "d-1/"+p.ID, CmdHomeMove, PlacementPayload{Preview: d, On: no()}),
			"digest preview": m.cmd(t, "d-1/"+p.ID, CmdHomePreview, PlacementPayload{Preview: d}),
		} {
			if got := m.c.decide(bg, c); !strings.HasPrefix(got, "refused") {
				t.Errorf("%s: %q", name, got)
			}
		}
		if len(m.f.called("push")) != 0 || m.srv.ensured != 0 {
			t.Error("a refused command moved the project")
		}
	})
	t.Run("one move at a time", func(t *testing.T) {
		m := newPlacementMac(t)
		p := addProject(t, m.db, "gamma", "private")
		pv, _ := m.c.Mover.Preview(context.Background(), p)
		if !m.c.Mover.TryLock(p.ID) {
			t.Fatal("lock")
		}
		defer m.c.Mover.Unlock()
		if got := m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, CmdHomeMove, PlacementPayload{Preview: PreviewDigest(pv)})); !strings.Contains(got, "already running") {
			t.Fatalf("concurrent move = %q", got)
		}
	})
	t.Run("without a mover the Mac refuses", func(t *testing.T) {
		m := newPlacementMac(t)
		m.c.Mover = nil
		p := addProject(t, m.db, "gamma", "private")
		if got := m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, CmdHomePreview, PlacementPayload{})); !strings.HasPrefix(got, "refused: this Mac cannot move") {
			t.Fatalf("preview = %q", got)
		}
	})
}

// The commands travel through the real poll and ack: the Mac's answer reaches
// the server's row whole, even when it is longer than an ordinary result.
func TestPlacementCommandsOverTheWire(t *testing.T) {
	e := newServerEnv(t)
	mac := newDB(t)
	f := newFakeExec(t, "main\nfeature\n")
	f.branches += strings.Repeat("topic/a-long-branch-name-for-the-wire-test\n", 50)
	c := newClient(t, mac, e.ts.URL, e.token)
	c.Now = func() time.Time { return e.now }
	c.Mover = &Mover{Cfg: testCfg, DB: mac, Server: &fakeHome{}, Exec: f.run}
	priv := addProject(t, mac, "gamma", "private")
	if _, err := e.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, ?, '')`, e.device+"/"+priv.ID, e.device, priv.ID); err != nil {
		t.Fatal(err)
	}
	id, err := e.srv.CreateCommand(e.device, e.device+"/"+priv.ID, CmdHomePreview, PlacementPayload{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := GetCommand(e.db, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != CommandApplied || !strings.HasPrefix(got.Result, ResultPreview) || len(got.Result) < 2100 {
		t.Fatalf("state %s, result %d bytes: %.80s", got.State, len(got.Result), got.Result)
	}
	var rep PreviewReport
	if err := json.Unmarshal([]byte(strings.TrimPrefix(got.Result, ResultPreview)), &rep); err != nil || len(rep.Branches) != 52 {
		t.Fatalf("stored preview is cut: %v, %d branches", err, len(rep.Branches))
	}
	// the limit follows the stored kind of the command, never the text of the result
	if resultLimit(CmdHomePreview) != maxResult || resultLimit(CmdHomeMove) != maxResult || resultLimit(CmdRun) != 2000 || resultLimit(CmdUpload) != 2000 {
		t.Error("result limits by kind are wrong")
	}
	// the Mac was handed the command by that poll: the server remembers when
	if got.Handed.IsZero() {
		t.Error("the hand-over was not recorded")
	}
	run, err := e.srv.CreateCommand(e.device, e.device+"/"+priv.ID, CmdRun, CommandPayload{Item: "T-1"})
	if err != nil {
		t.Fatal(err)
	}
	c.Apply = func(Command) (string, error) { return "preview: " + strings.Repeat("x", 5000), nil } // an ordinary command dressed up as a report
	if err := c.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r, err := GetCommand(e.db, run); err != nil || len(r.Result) > 2100 {
		t.Fatalf("an ordinary command's result keeps %d bytes (%v), want at most about 2000", len(r.Result), err)
	}
}

// A home move does not hold up the poll: it is handed over, runs in the background and acks when done.
func TestHomeMoveRunsOffThePollLoop(t *testing.T) {
	e := newServerEnv(t)
	mac := newDB(t)
	f := newFakeExec(t, "main\n")
	gate := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	var pushes atomic.Int32
	slow := func(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
		if name == "git" && len(args) > 0 && args[0] == "push" {
			pushes.Add(1)
			once.Do(func() { close(started) })
			<-gate
		}
		return f.run(ctx, dir, name, args...)
	}
	c := newClient(t, mac, e.ts.URL, e.token)
	c.Now = func() time.Time { return e.now }
	c.Mover = &Mover{Cfg: testCfg, DB: mac, Server: &fakeHome{}, Exec: slow}
	priv := addProject(t, mac, "gamma", "private")
	if _, err := e.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, ?, '')`, e.device+"/"+priv.ID, e.device, priv.ID); err != nil {
		t.Fatal(err)
	}
	pv, err := c.Mover.Preview(context.Background(), priv)
	if err != nil {
		t.Fatal(err)
	}
	key := e.device + "/" + priv.ID
	id, err := e.srv.CreateCommand(e.device, key, CmdHomeMove, PlacementPayload{Preview: PreviewDigest(pv)})
	if err != nil {
		t.Fatal(err)
	}
	polled := make(chan error, 1)
	go func() { polled <- c.Poll(context.Background()) }()
	select {
	case err := <-polled:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the poll waited for the move")
	}
	<-started // the push is running now, the poll has returned
	// another command is applied meanwhile, and a poll that hands the move over again neither applies nor fails it
	pause, err := e.srv.CreateCommand(e.device, e.device+"/", CmdDispatch, CommandPayload{Action: "pause"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := GetCommand(e.db, pause); got.State != CommandApplied {
		t.Errorf("a command behind the move was not applied: %+v", got)
	}
	// ...but nothing else is applied to the project being moved (a run, a merge, a new item would race
	// the push), and the dispatcher is not resumed meanwhile; pausing it is still fine
	var applied atomic.Int32
	c.Apply = func(Command) (string, error) { applied.Add(1); return "applied", nil }
	for _, kind := range []string{CmdRun, CmdMerge, CmdAdd, CmdDecide, CmdMove, CmdSendBack, CmdDiscard} {
		other := c.decide(bg, Command{ID: "x-" + kind, ProjectKey: key, Kind: kind, Payload: []byte(`{"item":"T-1"}`), Created: e.now.Unix()})
		if other != "refused: a move of this project is running; try again when it has finished" {
			t.Errorf("%s during a move = %q", kind, other)
		}
	}
	if applied.Load() != 0 {
		t.Errorf("%d commands reached Apply during the move", applied.Load())
	}
	resume, err := e.srv.CreateCommand(e.device, e.device+"/", CmdDispatch, CommandPayload{Action: "resume"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := GetCommand(e.db, resume); got.State != CommandFailed || !strings.Contains(got.Result, "a move is running") {
		t.Errorf("resume during a move = %+v", got)
	}
	if got, _ := GetCommand(e.db, id); got.State != CommandQueued || got.Handed.IsZero() {
		t.Errorf("the running move = %+v, want queued and handed over", got)
	}
	if n := pushes.Load(); n != 1 {
		t.Errorf("pushes while running = %d, want 1 (no second apply)", n)
	}
	close(gate)
	c.Wait()
	if err := c.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := GetCommand(e.db, id)
	if err != nil || got.State != CommandApplied || !strings.HasPrefix(got.Result, ResultMoved) {
		t.Fatalf("after the move: %+v %v", got, err)
	}
	if n := len(f.called("push")); n != 1 {
		t.Errorf("pushes = %d, want exactly 1", n)
	}
	if c.moveRunning(priv.ID) || c.anyMoveRunning() {
		t.Error("the move is over but the project still counts as moving")
	}
}

func TestPlacementPhase(t *testing.T) {
	now := time.Now()
	// q: a command created `created` ago, handed over `handed` ago (0 = not yet)
	q := func(kind string, created, handed time.Duration) CommandState {
		c := CommandState{Kind: kind, State: CommandQueued, Created: now.Add(-created)}
		if handed > 0 {
			c.Handed = now.Add(-handed)
		}
		return c
	}
	for _, tc := range []struct {
		name             string
		c                CommandState
		running, expired bool
	}{
		{"waiting for the Mac", q(CmdHomeMove, 2*time.Minute, 0), false, false},
		{"never handed over in ten minutes", q(CmdHomeMove, 11*time.Minute, 0), false, true},
		{"a move the Mac holds runs past the ten minutes", q(CmdHomeMove, 25*time.Minute, 20*time.Minute), true, false},
		{"a move may start at the end of its ten minutes and push for its timeout", q(CmdHomeMove, 10*time.Minute+MoveTimeout, time.Minute), true, false},
		{"a move silent past ttl + timeout + margin is lost", q(CmdHomeMove, 10*time.Minute+MoveTimeout+phaseMargin+time.Minute, time.Minute), false, true},
		{"a preview the Mac holds", q(CmdHomePreview, 5*time.Minute, 3*time.Minute), true, false},
		{"a preview that waits behind others is still running at its ttl", q(CmdHomePreview, 11*time.Minute, 10*time.Minute), true, false},
		{"a preview silent past ttl + margin is lost", q(CmdHomePreview, 14*time.Minute, time.Minute), false, true},
		{"answered commands are not phases", CommandState{Kind: CmdHomeMove, State: CommandApplied, Created: now.Add(-time.Hour)}, false, false},
		{"other kinds are not placement", q(CmdRun, 40*time.Minute, 0), false, false},
	} {
		if r, x := PlacementPhase(tc.c, now); r != tc.running || x != tc.expired {
			t.Errorf("%s: running %v expired %v, want %v %v", tc.name, r, x, tc.running, tc.expired)
		}
	}
}

// A bulk of three previews is queued, the poll hands all of them over at once and the Mac works through
// them one after the other behind a long job: measured from the hand-over the last would look lost
// long before the Mac gets to it. Measured from creation with the Mac's own limits, all three stay running
// until the Mac's ten minutes (plus margin) are over.
func TestPlacementPhaseOfPreviewsQueuedBehindEachOther(t *testing.T) {
	t0 := time.Now()
	mk := func(i int) CommandState {
		return CommandState{Kind: CmdHomePreview, State: CommandQueued, Created: t0.Add(time.Duration(i) * 20 * time.Second), Handed: t0.Add(time.Minute)}
	}
	for _, at := range []struct {
		after            time.Duration
		running, expired bool
	}{
		{2 * time.Minute, true, false},
		{9 * time.Minute, true, false}, // 8 minutes after the hand-over: the old window of 4 minutes had given up
		{12 * time.Minute, true, false},
		{14 * time.Minute, false, true}, // past ttl + margin from creation, whatever the hand-over
	} {
		for i := 0; i < 3; i++ {
			if r, x := PlacementPhase(mk(i), t0.Add(at.after)); r != at.running || x != at.expired {
				t.Errorf("preview %d at +%s: running %v expired %v, want %v %v", i, at.after, r, x, at.running, at.expired)
			}
		}
	}
}

func TestMoveUsesOnePreviewAndChecksTheCloneURL(t *testing.T) {
	m := newPlacementMac(t)
	p := addProject(t, m.db, "gamma", "private")
	pv, _ := m.c.Mover.Preview(context.Background(), p)
	m.f.calls = nil
	got := m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, CmdHomeMove, PlacementPayload{Preview: PreviewDigest(pv)}))
	if !strings.HasPrefix(got, ResultMoved) {
		t.Fatalf("move = %q", got)
	}
	if n := len(m.f.called("status")); n != 1 {
		t.Errorf("git status ran %d times in one move, want one preview", n)
	}
	for name, url := range map[string]string{
		"a foreign host":       "ssh://git@evil.example/baton/gamma.git",
		"credentials in a URL": "ssh://git:pw@forgejo.test/baton/gamma.git",
		"an option":            "--upload-pack=x",
		"https":                "https://forgejo.test/baton/gamma.git",
	} {
		m := newPlacementMac(t)
		m.srv.cloneURL = url
		p := addProject(t, m.db, "gamma", "private")
		pv, _ := m.c.Mover.Preview(context.Background(), p)
		got := m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, CmdHomeMove, PlacementPayload{Preview: PreviewDigest(pv)}))
		if !strings.HasPrefix(got, "error:") && !strings.HasPrefix(got, "refused:") {
			t.Errorf("%s: move = %q", name, got)
		}
		if len(m.f.called("push")) != 0 {
			t.Errorf("%s: pushed", name)
		}
		if slices.ContainsFunc(m.f.called("remote"), func(c []string) bool { return len(c) > 2 && c[2] == "add" }) {
			t.Errorf("%s: added a remote", name)
		}
	}
}

func TestPlacementTextsLoseCredentialsAndPaths(t *testing.T) {
	m := newPlacementMac(t)
	p := addProject(t, m.db, "gamma", "private")
	p.Path = t.TempDir()
	link := filepath.Join(t.TempDir(), "via-link")
	if err := os.Symlink(p.Path, link); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(p.Path)
	home, _ := os.UserHomeDir()
	in := "failed in " + real + " and " + p.Path + " (" + filepath.Join(home, ".config", "x") + ") on https://user:secret@forgejo.test/a.git and ssh://git@forgejo.test/b.git"
	out := scrubText(in, p)
	for _, bad := range []string{real, p.Path, home, "secret", "user:", "git@"} {
		if strings.Contains(out, bad) {
			t.Errorf("%q survived in %q", bad, out)
		}
	}
	if !strings.Contains(out, "gamma") || !strings.Contains(out, "forgejo.test/a.git") {
		t.Errorf("scrubbed too much: %q", out)
	}
	if got := stripUserinfo("https://tok@host/x and git@host:o/r.git"); got != "https://host/x and git@host:o/r.git" {
		t.Errorf("stripUserinfo = %q", got)
	}
}

// A placement command the Mac never took is not reused for a new click once it is past its ten minutes.
func TestQueueCommandReusesOnlyFreshPlacementCommands(t *testing.T) {
	e := newServerEnv(t)
	key := e.device + "/p-1"
	if _, err := e.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, 'p-1', '')`, key, e.device); err != nil {
		t.Fatal(err)
	}
	first, reused, err := e.srv.QueueCommand(e.device, key, CmdHomePreview, PlacementPayload{})
	if err != nil || reused {
		t.Fatal(first, reused, err)
	}
	again, reused, err := e.srv.QueueCommand(e.device, key, CmdHomePreview, PlacementPayload{})
	if err != nil || !reused || again != first {
		t.Fatalf("double click: %s reused=%v %v", again, reused, err)
	}
	e.now = e.now.Add(PlacementTTL + time.Minute)
	late, reused, err := e.srv.QueueCommand(e.device, key, CmdHomePreview, PlacementPayload{})
	if err != nil || reused || late == first {
		t.Fatalf("after the ten minutes: %s reused=%v %v", late, reused, err)
	}
}

// A move started from the Mac's own UI holds the same lock: commands for that project wait as well.
func TestMoveHeldByTheLocalEndpointBlocksOtherCommands(t *testing.T) {
	m := newPlacementMac(t)
	p := addProject(t, m.db, "gamma", "private")
	other := addProject(t, m.db, "delta", "private")
	if !m.c.Mover.TryLock(p.ID) {
		t.Fatal("no lock")
	}
	if got := m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, CmdRun, CommandPayload{Item: "T-1"})); !strings.Contains(got, "a move of this project is running") {
		t.Errorf("run during a local move = %q", got)
	}
	if got := m.c.decide(bg, m.cmd(t, "d-1/"+other.ID, CmdRun, CommandPayload{Item: "T-1"})); got != "applied" {
		t.Errorf("another project's command = %q, want it applied", got)
	}
	m.c.Mover.Unlock()
	if got := m.c.decide(bg, m.cmd(t, "d-1/"+p.ID, CmdRun, CommandPayload{Item: "T-1"})); got != "applied" {
		t.Errorf("run after the move = %q", got)
	}
}
