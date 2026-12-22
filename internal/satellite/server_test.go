package satellite

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/mcpserver"
	"baton/internal/projects"
)

// proxyEnv is a server with one server-homed project (baton/alpha) and one
// project that is not server-homed (beta), both with items.
type proxyEnv struct {
	*serverEnv
	alpha, beta projects.Project
}

func newProxyEnv(t *testing.T) *proxyEnv {
	t.Helper()
	e := &proxyEnv{serverEnv: newServerEnv(t)}
	e.alpha = addProject(t, e.db, "alpha", "private")
	e.beta = addProject(t, e.db, "beta", "private")
	homeOnServer(t, e.db, e.alpha, "baton/alpha")
	addItem(t, e.db, e.alpha, backlog.Item{Status: backlog.Blocked, Title: "agent job", Owner: "agent"})             // T-1
	addItem(t, e.db, e.alpha, backlog.Item{Status: backlog.Ready, Title: "deploy", Tags: []string{"prod"}})          // T-2
	addItem(t, e.db, e.alpha, backlog.Item{Status: backlog.Ready, Title: "rotate keys", Tags: []string{"Security"}}) // T-3
	addItem(t, e.db, e.alpha, backlog.Item{Status: backlog.Blocked, Title: "manual job", Owner: "owner"})            // T-4
	addItem(t, e.db, e.beta, backlog.Item{Status: backlog.Ready, Title: "beta job"})
	cfg := config.Default()
	e.srv.Backlog = func(ctx context.Context, op, projectID string, args json.RawMessage) (json.RawMessage, string, error) {
		return mcpserver.HandleBacklog(ctx, mcpserver.Options{DB: e.db, Config: cfg}, op, projectID, args)
	}
	return e
}

func (e *proxyEnv) files(t *testing.T) string {
	return readFile(t, backlog.OpenStore(e.alpha.Path).Path()) + "\x00" + readFile(t, backlog.OpenStore(e.beta.Path).Path())
}

func TestDeviceTokenCannotDispatch(t *testing.T) {
	cases := []struct {
		name, op, project string
		args              map[string]any
	}{
		{"add owner agent", "add", "baton/alpha", map[string]any{"title": "do it", "owner": "agent"}},
		{"add owner @agent", "add", "baton/alpha", map[string]any{"title": "do it", "owner": "@Agent"}},
		{"add @agent in title", "add", "baton/alpha", map[string]any{"title": "do it @agent"}},
		{"add prod tag", "add", "baton/alpha", map[string]any{"title": "ship", "tags": []string{"prod"}}},
		{"add security tag", "add", "baton/alpha", map[string]any{"title": "ship", "tags": []string{"#security"}}},
		{"add prod token in title", "add", "baton/alpha", map[string]any{"title": "ship it #prod"}},
		// A separator inside a tag or title must not smuggle an owner or a
		// protected tag past the raw-input checks.
		{"add tab-joined @agent in a tag", "add", "baton/alpha", map[string]any{"title": "harmless", "tags": []string{"x\t@agent"}}},
		{"add vtab-joined @agent in a tag", "add", "baton/alpha", map[string]any{"title": "harmless", "tags": []string{"x\v@agent"}}},
		{"add nbsp-joined @agent in a tag", "add", "baton/alpha", map[string]any{"title": "harmless", "tags": []string{"x\u00a0@agent"}}},
		{"add formfeed-joined @agent in a tag", "add", "baton/alpha", map[string]any{"title": "harmless", "tags": []string{"x\f@agent"}}},
		{"add CR-joined #prod in a tag", "add", "baton/alpha", map[string]any{"title": "harmless", "tags": []string{"x\r#prod"}}},
		{"add LF-joined #security in a tag", "add", "baton/alpha", map[string]any{"title": "harmless", "tags": []string{"x\n#security"}}},
		{"add NUL in a tag", "add", "baton/alpha", map[string]any{"title": "harmless", "tags": []string{"x\x00@agent"}}},
		{"add tab-joined @agent in the title", "add", "baton/alpha", map[string]any{"title": "harmless\t@agent"}},
		{"add vtab-joined @agent in the title", "add", "baton/alpha", map[string]any{"title": "harmless\v@agent"}},
		{"add em-space-joined #security in the title", "add", "baton/alpha", map[string]any{"title": "harmless\u2003#security"}},
		{"propose @agent in title", "propose", "baton/alpha", map[string]any{"title": "q @agent", "context": "c",
			"options": []string{"a", "b"}, "recommendation": "a"}},
		{"update sets owner agent", "update", "baton/alpha", map[string]any{"id": "T-4", "status": "ready", "owner": "agent"}},
		{"move @agent item to ready", "update", "baton/alpha", map[string]any{"id": "T-1", "status": "ready"}},
		{"move @agent item to ready, lower case id", "update", "baton/alpha", map[string]any{"id": "t-1", "status": "Ready"}},
		{"note on a prod item", "update", "baton/alpha", map[string]any{"id": "T-2", "note_key": "Context", "note_text": "x"}},
		{"move a security item", "update", "baton/alpha", map[string]any{"id": "T-3", "status": "doing"}},
		{"write to a project not server-homed", "add", "baton/beta", map[string]any{"title": "plain"}},
		{"write to an unknown key", "add", "", map[string]any{"title": "plain"}},
		{"list of a project not server-homed", "list", "baton/beta", map[string]any{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newProxyEnv(t)
			before := e.files(t)
			raw, _ := json.Marshal(c.args)
			code, body := e.do(t, http.MethodPost, "/api/sat/backlog/"+c.op, BacklogRequest{Project: c.project, Args: raw})
			if code != http.StatusForbidden {
				t.Fatalf("status %d, want 403: %s", code, body)
			}
			if after := e.files(t); after != before {
				t.Fatalf("backlog changed:\n%s", after)
			}
		})
	}
	t.Run("allowed writes still work", func(t *testing.T) {
		e := newProxyEnv(t)
		for _, c := range []struct {
			op   string
			args map[string]any
		}{
			{"add", map[string]any{"title": "plain task", "owner": "owner", "tags": []string{"deps"}}},
			{"update", map[string]any{"id": "T-4", "status": "ready"}},
			{"update", map[string]any{"id": "T-1", "note_key": "Context", "note_text": "more info"}},
			{"propose", map[string]any{"title": "which db", "context": "c", "options": []string{"a", "b"}, "recommendation": "a"}},
			{"list", map[string]any{}},
		} {
			raw, _ := json.Marshal(c.args)
			code, body := e.do(t, http.MethodPost, "/api/sat/backlog/"+c.op, BacklogRequest{Project: "baton/alpha", Args: raw})
			if code != http.StatusOK {
				t.Fatalf("%s: status %d: %s", c.op, code, body)
			}
		}
		got := readFile(t, backlog.OpenStore(e.alpha.Path).Path())
		for _, want := range []string{"plain task", "which db", "more info"} {
			if !strings.Contains(got, want) {
				t.Errorf("BACKLOG.md lacks %q:\n%s", want, got)
			}
		}
	})
}

func TestBatchIdempotent(t *testing.T) {
	e := newServerEnv(t)
	var mu sync.Mutex
	var got []int64
	e.srv.Ingest = func(_ *sql.Tx, device string, it BatchItem) error {
		mu.Lock()
		defer mu.Unlock()
		if device != e.device {
			t.Errorf("device %s", device)
		}
		got = append(got, it.Seq)
		return nil
	}
	e.srv.Own = func(time.Time) (float64, int) { return 12.5, 2 }
	item := func(seq int64) BatchItem {
		return BatchItem{Seq: seq, Kind: KindUsage, Payload: json.RawMessage(`{"n":1}`)}
	}
	sp := &Spend{Day: "2026-12-18", USD: 7, CodexRuns: 1}
	steps := []struct {
		items          []BatchItem
		applied, dupes int
	}{
		{[]BatchItem{item(1), item(2)}, 2, 0},
		{[]BatchItem{item(1), item(2)}, 0, 2},
		{[]BatchItem{item(1), item(2), item(3)}, 1, 2},
		{[]BatchItem{{Seq: 4, Kind: "future_kind", Payload: json.RawMessage(`{}`)}}, 0, 0},
	}
	for i, s := range steps {
		code, body := e.do(t, http.MethodPost, "/api/sat/batch", Batch{V: 1, Device: e.device, Seq: s.items[0].Seq, Items: s.items, Spend: sp})
		if code != http.StatusOK {
			t.Fatalf("step %d: %d %s", i, code, body)
		}
		var res BatchResponse
		if err := json.Unmarshal(body, &res); err != nil {
			t.Fatal(err)
		}
		if res.Applied != s.applied || res.Duplicates != s.dupes {
			t.Errorf("step %d: applied %d dupes %d, want %d %d", i, res.Applied, res.Duplicates, s.applied, s.dupes)
		}
		if res.Spend.USD != 12.5 || res.Spend.CodexRuns != 2 || res.Spend.Day != "2026-12-18" {
			t.Errorf("step %d: server spend %+v", i, res.Spend)
		}
	}
	if len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 3 {
		t.Errorf("ingested %v, want [1 2 3]", got)
	}
	if usd, runs := External(e.db)("2026-12-18"); usd != 7 || runs != 1 {
		t.Errorf("stored satellite spend %v %d", usd, runs)
	}
	for _, bad := range []struct {
		name string
		b    Batch
		code int
	}{
		{"version 2", Batch{V: 2, Device: e.device}, http.StatusBadRequest},
		{"other device", Batch{V: 1, Device: "d-other"}, http.StatusForbidden},
		{"seq out of order", Batch{V: 1, Device: e.device, Items: []BatchItem{item(9), item(8)}}, http.StatusBadRequest},
	} {
		if code, body := e.do(t, http.MethodPost, "/api/sat/batch", bad.b); code != bad.code {
			t.Errorf("%s: %d %s, want %d", bad.name, code, body, bad.code)
		}
	}
	if len(got) != 3 {
		t.Errorf("a refused batch was ingested: %v", got)
	}
}

func TestRevokedDevice401(t *testing.T) {
	e := newServerEnv(t)
	var stored string
	if err := e.db.QueryRow(`SELECT token_hash FROM devices WHERE id = ?`, e.device).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == e.token || strings.Contains(stored, strings.Split(e.token, ".")[2]) {
		t.Fatal("token stored in clear")
	}
	if code, body := e.do(t, http.MethodGet, "/api/sat/commands", nil); code != http.StatusOK {
		t.Fatalf("paired device: %d %s", code, body)
	}
	parts := strings.Split(e.token, ".")
	for name, tok := range map[string]string{
		"no token":       "",
		"wrong secret":   parts[0] + "." + parts[1] + ".AAAA" + parts[2][4:],
		"unknown device": parts[0] + ".d-00000000." + parts[2],
		"garbage":        "hello",
	} {
		if code, _ := doReq(t, e.ts.URL, tok, http.MethodGet, "/api/sat/commands", nil); code != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, code)
		}
	}
	if err := e.srv.Revoke(e.device); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/sat/commands", "/api/sat/batch", "/api/sat/backlog/add", "/api/sat/home/move"} {
		method := http.MethodPost
		if path == "/api/sat/commands" {
			method = http.MethodGet
		}
		if code, _ := e.do(t, method, path, map[string]any{}); code != http.StatusUnauthorized {
			t.Errorf("revoked device on %s: %d, want 401", path, code)
		}
	}
	if err := e.srv.Revoke("d-nope"); err == nil {
		t.Error("revoking an unknown device succeeded")
	}
}

func TestDevicesAPI(t *testing.T) {
	e := newServerEnv(t)
	code, body := doReq(t, e.ts.URL, "", http.MethodGet, "/api/devices", nil)
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	var out struct {
		Devices []map[string]any `json:"devices"`
	}
	if err := json.Unmarshal(body, &out); err != nil || len(out.Devices) != 1 {
		t.Fatalf("%v %s", err, body)
	}
	d := out.Devices[0]
	if d["id"] != e.device || d["name"] != "mac" || d["revoked"] != false || d["last_seen"] != nil {
		t.Errorf("device %v", d)
	}
	if code, _ := doReq(t, e.ts.URL, "", http.MethodPost, "/api/devices/"+e.device+"/revoke", map[string]any{}); code != http.StatusOK {
		t.Errorf("revoke: %d", code)
	}
	if code, _ := doReq(t, e.ts.URL, "", http.MethodPost, "/api/devices/d-nope/revoke", map[string]any{}); code != http.StatusNotFound {
		t.Errorf("revoke unknown: %d", code)
	}
	_, body = doReq(t, e.ts.URL, "", http.MethodGet, "/api/devices", nil)
	if !strings.Contains(string(body), `"revoked":true`) {
		t.Errorf("not revoked: %s", body)
	}
}

func TestCreateCommandRules(t *testing.T) {
	e := newServerEnv(t)
	if _, err := e.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, 'abc', ''), (?, ?, 'work-1', '')`,
		e.device+"/abc", e.device, e.device+"/work-1", e.device); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, device, key, kind string
		ok                      bool
	}{
		{"decide", e.device, e.device + "/abc", CmdDecide, true},
		{"merge", e.device, e.device + "/abc", CmdMerge, true},
		{"unknown kind", e.device, e.device + "/abc", "push", false},
		{"other device's project", "d-other", e.device + "/abc", CmdMove, false},
		{"unknown project", e.device, e.device + "/zzz", CmdMove, false},
		{"uploads off", e.device, e.device + "/work-1", CmdDecide, false},
	}
	for _, c := range cases {
		_, err := e.srv.CreateCommand(c.device, c.key, c.kind, map[string]string{"id": "T-1"})
		if (err == nil) != c.ok {
			t.Errorf("%s: err %v", c.name, err)
		}
	}
}

// TestHomeCloneOnlyAfterHomeMove: /api/sat/home/clone clones and binds only a
// key the device announced with /api/sat/home/move, never one it slipped
// into project_keys through a batch, and never rebinds a project that is
// server-homed under another key.
func TestHomeCloneOnlyAfterHomeMove(t *testing.T) {
	owner := config.Default().Server.ForgejoOwner
	batchProject := func(t *testing.T, e *serverEnv, seq int64, id string) {
		t.Helper()
		payload, _ := json.Marshal(ProjectPayload{ProjectID: id})
		if code, body := e.do(t, http.MethodPost, "/api/sat/batch", Batch{V: Version, Device: e.device, Seq: seq,
			Items: []BatchItem{{Seq: seq, Kind: KindProject, Payload: payload}}}); code != http.StatusOK {
			t.Fatalf("batch: %d %s", code, body)
		}
	}
	t.Run("batch-ingested keys are refused", func(t *testing.T) {
		e := newServerEnv(t)
		repos := &fakeRepos{}
		e.srv.Repos = repos
		batchProject(t, e, 1, "gamma")
		batchProject(t, e, 2, "../x")
		for _, key := range []string{e.device + "/gamma", e.device + "/../x", owner + "/gamma"} {
			if code, body := e.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: key}); code == http.StatusOK {
				t.Errorf("clone %s: %d %s", key, code, body)
			}
		}
		if len(repos.cloned) != 0 {
			t.Fatalf("server cloned %v", repos.cloned)
		}
	})
	t.Run("malformed keys are refused", func(t *testing.T) {
		e := newServerEnv(t)
		repos := &fakeRepos{}
		e.srv.Repos = repos
		for _, key := range []string{"other/gamma", owner + "/gamma.git", owner + "/../gamma", owner + "/a/b", "gamma", owner + "/"} {
			if code, body := e.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: key}); code == http.StatusOK {
				t.Errorf("clone %q: %d %s", key, code, body)
			}
		}
		if len(repos.cloned) != 0 {
			t.Fatalf("server cloned %v", repos.cloned)
		}
	})
	t.Run("a project homed under another key is not rebound", func(t *testing.T) {
		e := newServerEnv(t)
		repos := &fakeRepos{}
		e.srv.Repos = repos
		if err := setHome(e.db, "srv-gamma", HomeServer, owner+"/older"); err != nil {
			t.Fatal(err)
		}
		if code, body := e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "gamma", LocalID: "gamma"}); code != http.StatusOK {
			t.Fatalf("move: %d %s", code, body)
		}
		if code, body := e.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: owner + "/gamma"}); code != http.StatusConflict {
			t.Fatalf("clone: %d %s, want 409", code, body)
		}
		var repo string
		if err := e.db.QueryRow(`SELECT forgejo_repo FROM project_home WHERE project_id = 'srv-gamma'`).Scan(&repo); err != nil || repo != owner+"/older" {
			t.Fatalf("home rebound to %q (%v)", repo, err)
		}
	})
	t.Run("a pending move clones once", func(t *testing.T) {
		e := newServerEnv(t)
		repos := &fakeRepos{}
		e.srv.Repos = repos
		if code, body := e.do(t, http.MethodPost, "/api/sat/home/move", HomeMoveRequest{Name: "gamma", LocalID: "gamma"}); code != http.StatusOK {
			t.Fatalf("move: %d %s", code, body)
		}
		for range 2 {
			code, body := e.do(t, http.MethodPost, "/api/sat/home/clone", HomeCloneRequest{Key: owner + "/gamma"})
			if code != http.StatusOK || !strings.Contains(string(body), "srv-gamma") {
				t.Fatalf("clone: %d %s", code, body)
			}
		}
		if len(repos.cloned) != 1 {
			t.Fatalf("server clones %v", repos.cloned)
		}
	})
}

// A Mac whose database was reset starts a new epoch: its restarted seqs are
// new items, not duplicates. The server also reports its running caps.
func TestBatchEpochAndReserved(t *testing.T) {
	e := newServerEnv(t)
	n := 0
	e.srv.Ingest = func(*sql.Tx, string, BatchItem) error { n++; return nil }
	item := BatchItem{Seq: 1, Kind: KindUsage, Payload: json.RawMessage(`{"n":1}`)}
	for i, ep := range []string{"e1", "e1", "e2"} {
		code, body := e.do(t, http.MethodPost, "/api/sat/batch", Batch{V: 1, Device: e.device, Epoch: ep, Seq: 1, Items: []BatchItem{item}})
		if code != http.StatusOK {
			t.Fatalf("batch %d: %d %s", i, code, body)
		}
	}
	if n != 2 {
		t.Errorf("ingested %d items, want 2 (epoch e1 once, e2 once)", n)
	}
	if _, err := e.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, cap_usd)
		VALUES ('r1','p','T-1','claude','sonnet','m','baton/T-1','main','/w','running',1,8)`); err != nil {
		t.Fatal(err)
	}
	if got := e.srv.ownSpend().Reserved; got != 8 {
		t.Errorf("server reserved %v, want 8 (cap of the running run)", got)
	}
}
