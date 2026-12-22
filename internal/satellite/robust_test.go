package satellite

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/usage"
)

// TestPooledBudgetCountsRunningRuns: the other side's running runs (their
// caps) count against the pool in both directions.
func TestPooledBudgetCountsRunningRuns(t *testing.T) {
	e := newServerEnv(t)
	mac := newDB(t)
	c := newClient(t, mac, e.ts.URL, e.token)
	c.Own = func(time.Time) (float64, int) { return 3, 0 }
	c.Now = func() time.Time { return e.now }
	p := addProject(t, mac, "gamma", "private")
	if _, err := mac.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, usd, cap_usd)
		VALUES ('r-1', ?, 'T-1', 'claude', 'm', 'm', 'baton/T-1', 'main', '/w', 'running', ?, 0, 10)`, p.ID, e.now.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := c.Push(context.Background()); err != nil {
		t.Fatal(err)
	}
	today := day(e.now)
	if usd, _ := External(e.db)(today); usd != 13 {
		t.Fatalf("server sees the Mac at $%v, want $3 spent + $10 reserved", usd)
	}
	// The other direction: what the server reports as reserved counts too.
	if err := storeSpend(mac, ServerDevice, Spend{Day: today, USD: 30, Reserved: 15}, e.now); err != nil {
		t.Fatal(err)
	}
	if usd, _ := External(mac)(today); usd != 45 {
		t.Fatalf("Mac sees the server at $%v, want $45", usd)
	}
	if err := storeSpend(mac, ServerDevice, Spend{Day: today, USD: 1, Reserved: -1}, e.now); err == nil {
		t.Fatal("negative reservation stored")
	}
}

// TestCommandRecordedBeforeApply: a command is recorded as pending before it
// is applied; one found pending (the Mac stopped while applying it) is
// acknowledged as interrupted and never applied again.
func TestCommandRecordedBeforeApply(t *testing.T) {
	e := newServerEnv(t)
	mac := newDB(t)
	p := addProject(t, mac, "gamma", "private")
	key := e.device + "/" + p.ID
	if _, err := e.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, ?, '')`, key, e.device, p.ID); err != nil {
		t.Fatal(err)
	}
	first, err := e.srv.CreateCommand(e.device, key, CmdMove, CommandPayload{Item: "T-1", To: "blocked"})
	if err != nil {
		t.Fatal(err)
	}
	c := newClient(t, mac, e.ts.URL, e.token)
	c.Now = func() time.Time { return e.now }
	var applied []string
	c.Apply = func(cmd Command) (string, error) {
		var n int
		if err := mac.QueryRow(`SELECT COUNT(*) FROM sat_commands WHERE id = ? AND result IS NULL`, cmd.ID).Scan(&n); err != nil || n != 1 {
			t.Errorf("command %s not recorded as pending before apply: %d %v", cmd.ID, n, err)
		}
		applied = append(applied, cmd.ID)
		return "moved", nil
	}
	if err := c.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	var result string
	if err := mac.QueryRow(`SELECT result FROM sat_commands WHERE id = ?`, first).Scan(&result); err != nil || result != "moved" {
		t.Fatalf("result = %q %v", result, err)
	}

	// A crash between apply and the result: the row stays pending.
	second, err := e.srv.CreateCommand(e.device, key, CmdMove, CommandPayload{Item: "T-1", To: "ready"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mac.Exec(`INSERT INTO sat_commands (id, device, project_key, kind, payload, created) VALUES (?, ?, ?, ?, '{}', ?)`,
		second, ServerDevice, key, CmdMove, e.now.Unix()); err != nil {
		t.Fatal(err)
	}
	applied = nil
	if err := c.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(applied) != 0 {
		t.Fatalf("an interrupted command was applied again: %v", applied)
	}
	var acked int64
	if err := e.db.QueryRow(`SELECT acked, result FROM sat_commands WHERE id = ?`, second).Scan(&acked, &result); err != nil {
		t.Fatal(err)
	}
	if acked == 0 || !strings.HasPrefix(result, "interrupted") {
		t.Fatalf("server: acked %d result %q, want interrupted", acked, result)
	}
}

// TestBatchCarriesEpoch: every batch names the Mac database's epoch, a
// random id kept in that database, so a reset database (seqs from 1 again)
// is not deduplicated against the old one.
func TestBatchCarriesEpoch(t *testing.T) {
	var mu sync.Mutex
	var epochs []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b Batch
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			t.Error(err)
		}
		mu.Lock()
		epochs = append(epochs, b.Epoch)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(BatchResponse{V: Version, Spend: Spend{Day: "2026-12-18"}})
	}))
	defer ts.Close()
	tok := "bt1.d-12345678.secret"
	mac := newDB(t)
	c := newClient(t, mac, ts.URL, tok)
	for range 2 {
		if err := c.Outbox.Enqueue(KindUsage, map[string]string{"n": "1"}); err != nil {
			t.Fatal(err)
		}
		if err := c.Push(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	c2 := newClient(t, newDB(t), ts.URL, tok) // the Mac after a database reset
	if err := c2.Push(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(epochs) < 3 || epochs[0] == "" || epochs[0] != epochs[1] || epochs[len(epochs)-1] == epochs[0] {
		t.Fatalf("epochs = %q: want one stable epoch per database, a new one after a reset", epochs)
	}
}

// TestExporterBlanksUnsafeSessions: a session without a project shows its
// last action and item only when its directory is under a private root;
// under a work root or nowhere known they stay on the Mac.
func TestExporterBlanksUnsafeSessions(t *testing.T) {
	db := newDB(t)
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.Local)
	root := t.TempDir()
	cfg := config.Default()
	cfg.Roots = []config.Root{{Path: filepath.Join(root, "work"), Profile: "work"}, {Path: filepath.Join(root, "personal"), Profile: "private"}}
	for _, s := range []struct{ id, cwd string }{
		{"work", filepath.Join(root, "work", "payments")},
		{"private", filepath.Join(root, "personal", "scratch")},
		{"nowhere", "/tmp/elsewhere"},
		{"unknown", ""},
	} {
		if _, err := db.Exec(`INSERT INTO agent_sessions (tool, session, project_id, item_id, model, state, state_since, last_action, last_seen, origin, cwd)
			VALUES ('claude', ?, '', 'T-7', 'm', 'working', ?, 'Edit payments-config.yaml', ?, 'owner', ?)`, s.id, now.UnixMilli(), now.UnixMilli(), s.cwd); err != nil {
			t.Fatal(err)
		}
	}
	sink := &recSink{}
	x := &Exporter{DB: db, Cfg: cfg, Sink: sink, Now: func() time.Time { return now }, Prices: func() (usage.Prices, error) { return usage.SeedPrices(), nil }}
	if err := x.Export(); err != nil {
		t.Fatal(err)
	}
	got := map[string]SessionPayload{}
	for _, it := range sink.items {
		if it.Kind != KindSession {
			continue
		}
		var p SessionPayload
		if err := json.Unmarshal(it.Payload, &p); err != nil {
			t.Fatal(err)
		}
		got[p.Session] = p
	}
	for id, wantAction := range map[string]string{"work": "", "private": "Edit payments-config.yaml", "nowhere": "", "unknown": ""} {
		p, ok := got[id]
		if !ok {
			continue // dropping it is fine too
		}
		if p.LastAction != wantAction || (wantAction == "" && p.ItemID != "") {
			t.Errorf("%s: last action %q item %q, want action %q", id, p.LastAction, p.ItemID, wantAction)
		}
	}
	if _, ok := got["private"]; !ok {
		t.Error("the private session was not exported")
	}
}

// TestHomedProjectRefusesLocalWrites: after a move, the Applier refuses
// backlog commands for the project, the project stays tracked, and the
// home is the server.
func TestHomedProjectRefusesLocalWrites(t *testing.T) {
	db := newDB(t)
	p := addProject(t, db, "gamma", "private")
	task := addItem(t, db, p, backlog.Item{Status: backlog.Ready, Title: "Do it", Owner: "agent"})
	f := newFakeExec(t, "refs/heads/main\n")
	if _, _, err := (&Mover{Cfg: testCfg, DB: db, Server: &fakeHome{}, Exec: f.run}).Move(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	got, err := projects.Get(db, p.ID)
	if err != nil || got.Track != projects.TrackTracked {
		t.Fatalf("after the move: %+v %v, want still tracked", got, err)
	}
	if err := RefuseHomed(db, config.RoleSatellite, p); !errors.Is(err, ErrHomedOnServer) || !strings.Contains(err.Error(), "homed on the server") {
		t.Fatalf("RefuseHomed = %v", err)
	}
	if err := RefuseHomed(db, config.RoleServer, p); err != nil {
		t.Fatalf("the server writes its own projects: %v", err)
	}
	a := &Applier{DB: db, Cfg: config.Default(), Deps: actions.Deps{DB: db}, RunCtx: context.Background()}
	if _, err := a.Apply(cmdFor(t, p, CmdMove, CommandPayload{Item: task.ID, To: "blocked", Note: "Blocked: x"})); !errors.Is(err, ErrHomedOnServer) {
		t.Fatalf("Applier on a server-homed project: %v", err)
	}
	if st := status(t, p, task.ID); st != backlog.Ready {
		t.Fatalf("the Mac wrote the moved project's backlog: %v", st)
	}
}

func TestMovePushesAtomicFullRefs(t *testing.T) {
	db := newDB(t)
	p := addProject(t, db, "gamma", "private")
	// A tag named like a branch makes `refname:short` ambiguous ("heads/x").
	f := newFakeExec(t, "refs/heads/main\nrefs/heads/release\nrefs/heads/baton/T-1-x\n")
	pv, _, err := (&Mover{Cfg: testCfg, DB: db, Server: &fakeHome{}, Exec: f.run}).Move(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pv.Branches, []string{"main", "release"}) || !slices.Equal(pv.Skipped, []string{"baton/T-1-x"}) {
		t.Fatalf("preview %v / %v", pv.Branches, pv.Skipped)
	}
	refs := f.called("for-each-ref")
	if len(refs) == 0 || !slices.Contains(refs[0], "--format=%(refname)") {
		t.Fatalf("for-each-ref %v", refs)
	}
	want := [][]string{ // main alone first, so Forgejo makes it the default branch
		{"git", "push", "--atomic", "forgejo", "refs/heads/main:refs/heads/main"},
		{"git", "push", "--atomic", "forgejo", "refs/heads/release:refs/heads/release"},
	}
	if pushes := f.called("push"); !slices.EqualFunc(pushes, want, slices.Equal[[]string]) {
		t.Fatalf("push %v, want %v", pushes, want)
	}
}

func TestDispatchHold(t *testing.T) {
	db := newDB(t)
	p := addProject(t, db, "gamma", "private")
	if h, _ := GetHome(db, p.ID); h.DispatchHold {
		t.Fatal("a project without a home row is held")
	}
	for _, hold := range []bool{true, false, true} {
		if err := SetDispatchHold(db, p.ID, hold); err != nil {
			t.Fatal(err)
		}
		if h, _ := GetHome(db, p.ID); h.DispatchHold != hold {
			t.Fatalf("hold = %v, want %v", h.DispatchHold, hold)
		}
	}
}
