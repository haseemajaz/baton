package satellite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/mcpserver"
	"baton/internal/projects"
	"baton/internal/usage"
)

// flaky fronts a handler: down answers 503, lose applies the request and
// then answers 502 (the response is lost), up passes through.
type flaky struct {
	mode atomic.Value // "down" | "lose" | "up"
	next http.Handler
}

func (f *flaky) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch f.mode.Load() {
	case "down":
		w.WriteHeader(http.StatusServiceUnavailable)
	case "lose":
		f.next.ServeHTTP(httptest.NewRecorder(), r)
		w.WriteHeader(http.StatusBadGateway)
	default:
		f.next.ServeHTTP(w, r)
	}
}

func TestOutboxReplaysOnceInOrder(t *testing.T) {
	e := newServerEnv(t)
	var mu sync.Mutex
	var got []string
	e.srv.Ingest = func(_ *sql.Tx, _ string, it BatchItem) error {
		mu.Lock()
		defer mu.Unlock()
		var p struct{ N string }
		_ = json.Unmarshal(it.Payload, &p)
		got = append(got, p.N)
		return nil
	}
	mux := http.NewServeMux()
	e.srv.Routes(mux)
	f := &flaky{next: mux}
	f.mode.Store("down")
	ts := httptest.NewServer(f)
	defer ts.Close()

	mac := newDB(t)
	c := newClient(t, mac, ts.URL, e.token)
	enqueue := func(ns ...string) {
		for _, n := range ns {
			if err := c.Outbox.Enqueue(KindUsage, map[string]string{"n": n}); err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx := context.Background()
	enqueue("1", "2", "3")
	for range 3 { // offline for several pushes
		if err := c.Push(ctx); !errors.Is(err, ErrUnreachable) {
			t.Fatalf("push while down: %v", err)
		}
	}
	enqueue("4", "5")
	f.mode.Store("lose") // the server stores 1..5 but the Mac never hears back
	if err := c.Push(ctx); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("push with lost answer: %v", err)
	}
	enqueue("6")
	f.mode.Store("up")
	if err := c.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := c.Outbox.Len(); n != 0 {
		t.Errorf("outbox still holds %d items", n)
	}
	if want := "1 2 3 4 5 6"; strings.Join(got, " ") != want {
		t.Errorf("server got %q, want %q (once each, in order)", strings.Join(got, " "), want)
	}
	if err := c.Push(ctx); err != nil { // heartbeat: nothing new
		t.Fatal(err)
	}
	if len(got) != 6 {
		t.Errorf("heartbeat re-sent items: %v", got)
	}
}

func TestExpiredCommandNotApplied(t *testing.T) {
	e := newServerEnv(t)
	mac := newDB(t)
	p := addProject(t, mac, "gamma", "private")
	key := e.device + "/" + p.ID
	if _, err := e.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, ?, '')`, key, e.device, p.ID); err != nil {
		t.Fatal(err)
	}
	real := e.now
	e.now = real.Add(-3 * time.Hour)
	oldID, err := e.srv.CreateCommand(e.device, key, CmdMerge, map[string]string{"id": "T-1"})
	if err != nil {
		t.Fatal(err)
	}
	e.now = real.Add(-10 * time.Minute)
	freshID, err := e.srv.CreateCommand(e.device, key, CmdDecide, map[string]string{"id": "D-1", "answer": "a"})
	if err != nil {
		t.Fatal(err)
	}
	e.now = real
	c := newClient(t, mac, e.ts.URL, e.token)
	c.Now = func() time.Time { return real }
	var applied []string
	c.Apply = func(cmd Command) (string, error) {
		applied = append(applied, cmd.ID)
		return "decided", nil
	}
	for range 2 {
		if err := c.Poll(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(applied) != 1 || applied[0] != freshID {
		t.Fatalf("applied %v, want only %s", applied, freshID)
	}
	for id, want := range map[string]string{oldID: "expired", freshID: "decided"} {
		var acked int64
		var result string
		if err := e.db.QueryRow(`SELECT acked, result FROM sat_commands WHERE id = ?`, id).Scan(&acked, &result); err != nil {
			t.Fatal(err)
		}
		if acked == 0 || !strings.HasPrefix(result, want) {
			t.Errorf("%s: acked %d result %q, want %q", id, acked, result, want)
		}
	}
}

// The server never hands out a command older than its validity (the Mac was away over
// the night): it acks it "expired" itself, whatever the kind, and a command already
// handed over is left to the Mac.
func TestServerExpiresCommandsTheMacNeverFetched(t *testing.T) {
	e := newServerEnv(t)
	real := e.now
	key := e.device + "/" // dispatch commands are device-wide
	create := func(age time.Duration, kind string, payload any) string {
		e.now = real.Add(-age)
		id, err := e.srv.CreateCommand(e.device, key, kind, payload)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	stale := create(2*time.Hour, CmdDispatch, CommandPayload{Action: "resume"})
	week := create(24*time.Hour, CmdDispatch, CommandPayload{Action: "pause"})
	handed := create(2*time.Hour, CmdDispatch, CommandPayload{Action: "pause"})
	if _, err := e.db.Exec(`UPDATE sat_commands SET handed = ? WHERE id = ?`, real.Add(-time.Hour).Unix(), handed); err != nil {
		t.Fatal(err)
	}
	fresh := create(5*time.Minute, CmdDispatch, CommandPayload{Action: "pause"})
	e.now = real
	code, body := e.do(t, http.MethodGet, "/api/sat/commands", nil)
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	var resp PollResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range resp.Commands {
		got = append(got, c.ID)
	}
	if want := []string{handed, fresh}; !slices.Equal(got, want) {
		t.Fatalf("handed out %v, want only the handed-over %s and the fresh %s", got, handed, fresh)
	}
	for _, id := range []string{stale, week} {
		var acked int64
		var result string
		if err := e.db.QueryRow(`SELECT COALESCE(acked, 0), COALESCE(result, '') FROM sat_commands WHERE id = ?`, id).Scan(&acked, &result); err != nil {
			t.Fatal(err)
		}
		if acked == 0 || !strings.HasPrefix(result, "expired") || !strings.Contains(result, "30 minutes") || commandState(acked, result) != CommandFailed {
			t.Errorf("%s: acked %d result %q", id, acked, result)
		}
	}
	for _, id := range []string{handed, fresh} {
		var acked int64
		_ = e.db.QueryRow(`SELECT COALESCE(acked, 0) FROM sat_commands WHERE id = ?`, id).Scan(&acked)
		if acked != 0 {
			t.Errorf("%s was acked by the server", id)
		}
	}
}

func TestCommandRefusals(t *testing.T) {
	mac := newDB(t)
	priv := addProject(t, mac, "gamma", "private")
	workp := addProject(t, mac, "shop", "work")
	moved := addProject(t, mac, "moved", "private")
	homeOnServer(t, mac, moved, "baton/moved")
	now := time.Now()
	c := &Client{DB: mac, Now: func() time.Time { return now }, Apply: func(Command) (string, error) { return "done", nil }}
	cases := []struct {
		name, key, kind string
		created         time.Time
		want            string
	}{
		{"fresh private", "d-1/" + priv.ID, CmdMove, now, "done"},
		{"expired", "d-1/" + priv.ID, CmdMove, now.Add(-CommandTTL - time.Minute), "expired"},
		{"unknown kind", "d-1/" + priv.ID, "push", now, "refused"},
		{"work uploads off", "d-1/" + workp.ID, CmdDecide, now, "refused: uploads are off"},
		{"pseudonym key", "d-1/work-1", CmdDecide, now, "refused: uploads are off"},
		{"server-homed", "d-1/" + moved.ID, CmdMerge, now, "refused"},
		{"unknown project", "d-1/nope", CmdMerge, now, "refused"},
	}
	for _, tc := range cases {
		got := c.decide(bg, Command{ID: "c", ProjectKey: tc.key, Kind: tc.kind, Created: tc.created.Unix()})
		if !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s: %q, want prefix %q", tc.name, got, tc.want)
		}
	}
}

func TestPooledBudget(t *testing.T) {
	e := newServerEnv(t)
	e.srv.Own = func(time.Time) (float64, int) { return 45, 6 }
	mac := newDB(t)
	c := newClient(t, mac, e.ts.URL, e.token)
	c.Own = func(time.Time) (float64, int) { return 3, 0 }
	// One clock for both sides: the wall clock would split the days at
	// midnight (the server env's clock is fixed).
	clock := func() time.Time { return e.now }
	c.Now = clock
	if err := c.Push(context.Background()); err != nil {
		t.Fatal(err)
	}
	today := e.now.Format("2006-01-02")
	if usd, runs := External(mac)(today); usd != 45 || runs != 6 {
		t.Fatalf("Mac sees server spend %v/%d, want 45/6", usd, runs)
	}
	if usd, _ := External(e.db)(e.now.Format("2006-01-02")); usd != 3 {
		t.Fatalf("server sees Mac spend %v, want 3", usd)
	}
	if usd, _ := External(mac)("2026-01-01"); usd != 0 {
		t.Errorf("another day counted: %v", usd)
	}

	p := addProject(t, mac, "gamma", "private")
	addItem(t, mac, p, backlog.Item{Status: backlog.Ready, Title: "work", Size: "m"})                                // T-1, cap 10
	addItem(t, mac, p, backlog.Item{Status: backlog.Ready, Title: "codex work", Size: "s", Tags: []string{"codex"}}) // T-2
	cfg := config.Default()
	cfg.Dispatch.DailyUSD = 50
	cfg.Dispatch.CapUSD = map[string]float64{"s": 3, "m": 10, "l": 15}
	d := &dispatch.Dispatcher{DB: mac, Cfg: cfg, External: External(mac), Now: clock,
		Prices: func() (usage.Prices, error) { return usage.SeedPrices(), nil }}
	if _, err := d.RunNow(context.Background(), p.ID, "T-1"); err == nil || !strings.Contains(err.Error(), dispatch.ReasonBudget) {
		t.Errorf("$45 server spend + $10 cap: %v, want %q", err, dispatch.ReasonBudget)
	}
	if _, err := d.RunNow(context.Background(), p.ID, "T-2"); err == nil || !strings.Contains(err.Error(), "codex limit") {
		t.Errorf("6 server codex runs: %v, want codex limit", err)
	}
}

func TestClientHeadersAndErrors(t *testing.T) {
	var seen http.Header
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		switch r.URL.Path {
		case "/api/sat/commands":
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer ts.Close()
	c := newClient(t, newDB(t), ts.URL, "bt1.d-12345678.secret")
	err := c.Ping(context.Background())
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusFound {
		t.Errorf("redirect: %v", err)
	}
	if seen.Get("Authorization") != "Bearer bt1.d-12345678.secret" || seen.Get("CF-Access-Client-Id") != "cid" || seen.Get("CF-Access-Client-Secret") != "csecret" {
		t.Errorf("headers %v", seen)
	}
	if err := c.Push(context.Background()); !errors.As(err, &ae) || ae.Status != http.StatusUnauthorized {
		t.Errorf("401: %v", err)
	}
	ts.Close()
	if err := c.Ping(context.Background()); !errors.Is(err, ErrUnreachable) || err.Error() != "server unreachable, try again" {
		t.Errorf("closed server: %v", err)
	}
}

// mcpSession connects an MCP client to a baton MCP server.
func mcpSession(t *testing.T, o mcpserver.Options) *mcp.ClientSession {
	t.Helper()
	srv := mcpserver.New(o)
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Wait() })
	return cs
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func TestMCPProxyServerHomed(t *testing.T) {
	// Server: alpha is server-homed as baton/alpha.
	e := newProxyEnv(t)
	// Mac: its own clone of alpha, server-homed, and a local project beta.
	mac := newDB(t)
	alpha := addProject(t, mac, "alpha", "private")
	beta := addProject(t, mac, "beta", "private")
	homeOnServer(t, mac, alpha, "baton/alpha")
	macFile := backlog.OpenStore(alpha.Path).Path()

	cfg := config.Default()
	connect := func(url string) *mcp.ClientSession {
		return mcpSession(t, mcpserver.Options{DB: mac, Config: cfg, Cwd: alpha.Path, Remote: newClient(t, mac, url, e.token),
			Prices: func() (usage.Prices, error) { return usage.SeedPrices(), nil }})
	}

	t.Run("unreachable server writes nothing", func(t *testing.T) {
		down := httptest.NewServer(http.NotFoundHandler())
		down.Close()
		cs := connect(down.URL)
		for _, c := range []struct {
			tool string
			args map[string]any
		}{
			{"backlog_add", map[string]any{"title": "offline task"}},
			{"backlog_update", map[string]any{"id": "T-4", "status": "ready"}},
			{"decision_propose", map[string]any{"title": "q", "context": "c", "options": []string{"a", "b"}, "recommendation": "a"}},
			{"backlog_list", map[string]any{}},
		} {
			text, isErr := callTool(t, cs, c.tool, c.args)
			if !isErr || !strings.Contains(text, "server unreachable, try again") {
				t.Errorf("%s: %q (error %v)", c.tool, text, isErr)
			}
		}
		if _, err := os.Stat(macFile); !os.IsNotExist(err) {
			t.Errorf("local BACKLOG.md written: %v", err)
		}
	})

	t.Run("reachable server writes there only", func(t *testing.T) {
		before := readFile(t, backlog.OpenStore(e.alpha.Path).Path())
		cs := connect(e.ts.URL)
		text, isErr := callTool(t, cs, "backlog_add", map[string]any{"title": "proxied task", "size": "s"})
		if isErr || !strings.Contains(text, "proxied task") {
			t.Fatalf("add: %q", text)
		}
		after := readFile(t, backlog.OpenStore(e.alpha.Path).Path())
		if after == before || !strings.Contains(after, "proxied task") {
			t.Errorf("server BACKLOG.md:\n%s", after)
		}
		if _, err := os.Stat(macFile); !os.IsNotExist(err) {
			t.Errorf("local BACKLOG.md written: %v", err)
		}
		text, isErr = callTool(t, cs, "backlog_list", map[string]any{})
		if isErr || !strings.Contains(text, "proxied task") {
			t.Errorf("list: %q", text)
		}
		text, isErr = callTool(t, cs, "backlog_update", map[string]any{"id": "T-1", "status": "ready"})
		if !isErr || !strings.Contains(text, "refused") {
			t.Errorf("@agent to ready through the proxy: %q", text)
		}
		text, isErr = callTool(t, cs, "backlog_add", map[string]any{"project": beta.Name, "title": "local task"})
		if isErr || !strings.Contains(readFile(t, backlog.OpenStore(beta.Path).Path()), "local task") {
			t.Errorf("mac-homed project not written locally: %q", text)
		}
	})
}

// fakeRepos is a Forgejo stand-in for home move.
type fakeRepos struct {
	cloned     []string
	clonedKeys []string // owner/name of each clone
	adopted    []string // owner/name of each adopt lookup
	adoptErr   error
	canon      map[string]string // owner/name (lower case) -> Forgejo's spelling of the name
	warnings   []string          // what the protection check reports after a clone
	hang       bool              // the protection check blocks until its context ends
}

func (f *fakeRepos) ProtectionWarnings(ctx context.Context, _, _ string) []string {
	if f.hang {
		<-ctx.Done()
		return []string{"could not check: " + ctx.Err().Error()}
	}
	return f.warnings
}

func (f *fakeRepos) EnsureRepo(name string) (string, error) {
	return "ssh://git@forgejo.test/baton/" + name + ".git", nil
}

func (f *fakeRepos) AdoptRepo(owner, name string) (string, string, error) {
	f.adopted = append(f.adopted, owner+"/"+name)
	if f.adoptErr != nil {
		return "", "", f.adoptErr
	}
	if c, ok := f.canon[strings.ToLower(owner+"/"+name)]; ok {
		name = c
	}
	return "ssh://git@forgejo.test/" + owner + "/" + name + ".git", name, nil
}

func (f *fakeRepos) CloneProject(_ context.Context, owner, name, url string) (string, error) {
	f.cloned = append(f.cloned, url)
	f.clonedKeys = append(f.clonedKeys, owner+"/"+name)
	return "srv-" + name, nil
}

// The server's warnings about the new repo (main unprotected) reach the Mac's
// move result, also when the clone call is repeated.
func TestHomeMoveCarriesProtectionWarnings(t *testing.T) {
	e := newServerEnv(t)
	warn := "baton/gamma: branch main is not protected"
	e.srv.Repos = &fakeRepos{warnings: []string{warn}}
	mac := newDB(t)
	p := addProject(t, mac, "gamma", "private")
	c := newClient(t, mac, e.ts.URL, e.token)
	m := &Mover{Cfg: testCfg, DB: mac, Server: c, Exec: newFakeExec(t, "main\n").run}
	_, res, err := m.Move(context.Background(), p)
	if err != nil || len(res.Warnings) != 1 || res.Warnings[0] != warn {
		t.Fatalf("move: %+v %v", res, err)
	}
	again, err := c.CloneHome(context.Background(), res.Key)
	if err != nil || len(again.Warnings) != 1 || again.Warnings[0] != warn {
		t.Fatalf("repeated clone: %+v %v", again, err)
	}
	// The result is stored for the Setup checklist and an event records it.
	sts, err := ProtectionStates(e.db)
	if err != nil || len(sts) != 1 || sts[0].Repo != "baton/gamma" || sts[0].Note != warn || sts[0].Checked == 0 {
		t.Fatalf("protection states = %+v %v", sts, err)
	}
	var ev string
	if err := e.db.QueryRow(`SELECT text FROM events WHERE kind = 'home' ORDER BY id DESC LIMIT 1`).Scan(&ev); err != nil || !strings.Contains(ev, warn) {
		t.Fatalf("event = %q %v", ev, err)
	}
	// Protected after all: the stored note clears.
	e.srv.Repos.(*fakeRepos).warnings = nil
	if _, err := c.CloneHome(context.Background(), res.Key); err != nil {
		t.Fatal(err)
	}
	if sts, _ := ProtectionStates(e.db); len(sts) != 1 || sts[0].Note != "" || sts[0].Checked == 0 {
		t.Fatalf("after a clean check = %+v", sts)
	}
}

// A slow Forgejo cannot make a finished move fail: the check is capped and
// the clone answers anyway.
func TestHomeMoveProtectionCheckIsCapped(t *testing.T) {
	old := ProtectionTimeout
	ProtectionTimeout = 50 * time.Millisecond
	t.Cleanup(func() { ProtectionTimeout = old })
	e := newServerEnv(t)
	e.srv.Repos = &fakeRepos{hang: true}
	mac := newDB(t)
	p := addProject(t, mac, "gamma", "private")
	c := newClient(t, mac, e.ts.URL, e.token)
	m := &Mover{Cfg: testCfg, DB: mac, Server: c, Exec: newFakeExec(t, "main\n").run}
	start := time.Now()
	_, res, err := m.Move(context.Background(), p)
	if err != nil || res.ProjectID != "srv-gamma" || len(res.Warnings) != 1 {
		t.Fatalf("move: %+v %v", res, err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("move took %v", time.Since(start))
	}
}

func TestHomeMoveThroughServer(t *testing.T) {
	e := newServerEnv(t)
	repos := &fakeRepos{}
	e.srv.Repos = repos
	mac := newDB(t)
	p := addProject(t, mac, "gamma", "private")
	c := newClient(t, mac, e.ts.URL, e.token)
	fx := newFakeExec(t, "main\nbaton/T-1-x\n")
	m := &Mover{Cfg: testCfg, DB: mac, Server: c, Exec: fx.run}
	if _, res, err := m.Move(context.Background(), p); err != nil || res.ProjectID != "srv-gamma" {
		t.Fatalf("move: %+v %v", res, err)
	}
	if len(repos.cloned) != 1 {
		t.Errorf("server clones: %v", repos.cloned)
	}
	var home, repo string
	if err := e.db.QueryRow(`SELECT home, forgejo_repo FROM project_home WHERE project_id = 'srv-gamma'`).Scan(&home, &repo); err != nil || home != HomeServer || repo != "baton/gamma" {
		t.Errorf("server home %q %q %v", home, repo, err)
	}
	h, _ := GetHome(mac, p.ID)
	if h.Home != HomeServer || h.ForgejoRepo != "baton/gamma" {
		t.Errorf("mac home %+v", h)
	}
	// A poll confirms the home; a second move is refused by the server.
	if _, err := mac.Exec(`UPDATE project_home SET home = 'local'`); err != nil {
		t.Fatal(err)
	}
	if err := c.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h, _ := GetHome(mac, p.ID); h.Home != HomeServer {
		t.Errorf("poll did not confirm the home: %+v", h)
	}
	if _, err := c.EnsureHome(context.Background(), "", "gamma", p.ID); err == nil {
		t.Error("moving a server-homed project again succeeded")
	}
	if _, err := projects.Get(mac, p.ID); err != nil {
		t.Fatal(err)
	}
}

// Commands that are safe to apply late (a filed task, a decision's answer) keep their week; the
// clicks that act on a project (merge, run, send back, discard, move, dispatch) last 30 minutes.
// A task filed from Telegram two hours ago is still handed over; the same age kills a merge.
func TestCommandTTLDependsOnTheKind(t *testing.T) {
	for kind, want := range map[string]time.Duration{
		CmdRun: CommandTTL, CmdMerge: CommandTTL, CmdSendBack: CommandTTL, CmdDiscard: CommandTTL, CmdMove: CommandTTL, CmdDispatch: CommandTTL,
		CmdAdd: LateSafeTTL, CmdAddHeld: LateSafeTTL, CmdDecide: LateSafeTTL, CmdUpload: PlacementTTL, CmdHomeMove: PlacementTTL,
	} {
		if got := ttlOf(kind); got != want {
			t.Errorf("ttlOf(%s) = %v, want %v", kind, got, want)
		}
	}
	e := newServerEnv(t)
	real := e.now
	key := e.device + "/p1"
	if _, err := e.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, 'p1', '')`, key, e.device); err != nil {
		t.Fatal(err)
	}
	create := func(age time.Duration, kind string, payload any) string {
		e.now = real.Add(-age)
		id, err := e.srv.CreateCommand(e.device, key, kind, payload)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	held := create(2*time.Hour, CmdAddHeld, CommandPayload{Title: "t", Size: "s"})
	decide := create(5*time.Hour, CmdDecide, map[string]string{"id": "D-1", "answer": "a"})
	oldAdd := create(8*24*time.Hour, CmdAdd, CommandPayload{Title: "old", Size: "s"})
	click := create(2*time.Hour, CmdMerge, map[string]string{"id": "T-1"})
	e.now = real
	code, body := e.do(t, http.MethodGet, "/api/sat/commands", nil)
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	var resp PollResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range resp.Commands {
		got = append(got, c.ID)
	}
	if want := []string{held, decide}; !slices.Equal(got, want) {
		t.Fatalf("handed out %v, want the add_held %s and the decide %s only", got, held, decide)
	}
	for id, words := range map[string]string{click: "30 minutes", oldAdd: "7 days"} {
		var acked int64
		var result string
		if err := e.db.QueryRow(`SELECT COALESCE(acked, 0), COALESCE(result, '') FROM sat_commands WHERE id = ?`, id).Scan(&acked, &result); err != nil {
			t.Fatal(err)
		}
		if acked == 0 || !strings.HasPrefix(result, "expired") || !strings.Contains(result, words) {
			t.Errorf("%s: acked %d result %q, want expired within %s", id, acked, result, words)
		}
	}
	// The Mac applies a 2 h old add_held it is given and refuses a merge of that age.
	if (Command{Kind: CmdAddHeld, Created: real.Add(-2 * time.Hour).Unix()}).Expired(real) {
		t.Error("the Mac refused a 2 h old add_held")
	}
	if !(Command{Kind: CmdMerge, Created: real.Add(-2 * time.Hour).Unix()}).Expired(real) {
		t.Error("the Mac applied a 2 h old merge")
	}
}
