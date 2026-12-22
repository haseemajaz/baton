package satellite

import (
	"context"
	"database/sql"
	"sort"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/projects"
	"baton/internal/state"
)

// A work project exported while uploads were on disappears from the
// server when uploads go off: the Mac withdraws it and the server deletes
// every row naming it (project, items, runs, gates, sessions, totals). An
// untracked project is withdrawn the same way.
func TestWithdrawOnUploadOffAndUntrack(t *testing.T) {
	e := newServerEnv(t)
	e.srv.Ingest = func(tx *sql.Tx, device string, it BatchItem) error {
		return StoreBatchItem(tx, testWork, device, it, e.now)
	}
	mac := newDB(t)
	shop := addProject(t, mac, "shop-backend", "work")
	priv := addProject(t, mac, "gamma", "private")
	addItem(t, mac, shop, backlog.Item{Status: backlog.Ready, Title: "Secret shop feature"})
	addItem(t, mac, priv, backlog.Item{Status: backlog.Ready, Title: "Private item"})
	if err := SetUpload(mac, testCfg, shop, true); err != nil {
		t.Fatal(err)
	}
	c := newClient(t, mac, e.ts.URL, e.token)
	c.Now = func() time.Time { return e.now }
	x := &Exporter{DB: mac, Cfg: c.Cfg, Sink: c.Outbox, Now: c.Now, Prices: c.Prices}
	sync := func() {
		t.Helper()
		if err := x.Export(); err != nil {
			t.Fatal(err)
		}
		if err := c.Push(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	serverText := func() string {
		t.Helper()
		rows, err := e.db.Query(`SELECT payload FROM sat_state`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var all []string
		for rows.Next() {
			var p string
			_ = rows.Scan(&p)
			all = append(all, p)
		}
		var keys int
		_ = e.db.QueryRow(`SELECT COUNT(*) FROM project_keys WHERE local_id = ?`, shop.ID).Scan(&keys)
		if keys > 0 {
			all = append(all, "project_keys:"+shop.ID)
		}
		return strings.Join(all, "\n")
	}

	sync()
	if s := serverText(); !strings.Contains(s, "Secret shop feature") || !strings.Contains(s, "Private item") {
		t.Fatalf("not exported:\n%s", s)
	}
	list, _ := MacProjects(e.db, testCfg)
	if len(list) != 2 {
		t.Fatalf("listed %d projects", len(list))
	}

	// Uploads off: the server keeps nothing that names the project.
	if err := SetUpload(mac, testCfg, shop, false); err != nil {
		t.Fatal(err)
	}
	sync()
	if s := serverText(); strings.Contains(s, "Secret shop feature") || strings.Contains(s, shop.ID) || strings.Contains(s, "shop-backend") {
		t.Fatalf("server still holds the work project:\n%s", s)
	}
	if !strings.Contains(serverText(), "Private item") {
		t.Fatal("the private project went too")
	}
	list, _ = MacProjects(e.db, testCfg)
	for _, p := range list {
		if p.LocalID == shop.ID {
			t.Fatal("work project still listed")
		}
	}

	// Uploads on again: the project comes back complete.
	if err := SetUpload(mac, testCfg, shop, true); err != nil {
		t.Fatal(err)
	}
	sync()
	if !strings.Contains(serverText(), "Secret shop feature") {
		t.Fatal("project not sent again after uploads on")
	}

	// Untracked on the Mac: withdrawn as well.
	if err := projects.SetTrack(mac, priv.ID, projects.TrackIgnored); err != nil {
		t.Fatal(err)
	}
	sync()
	if strings.Contains(serverText(), "Private item") {
		t.Fatal("untracked project still on the server")
	}
}

// Second guard: rows of a work project with uploads off that were left
// behind (an old Mac build that never withdraws) are not listed.
func TestMacProjectsSkipsWorkUploadOff(t *testing.T) {
	e := newServerEnv(t)
	for _, it := range []BatchItem{
		{Kind: KindProject, Payload: []byte(`{"project_id":"shop","name":"shop","profile":"work","upload":false}`)},
		{Kind: KindItem, Payload: []byte(`{"project_id":"shop","id":"T-1","title":"Secret","status":"Ready"}`)},
		{Kind: KindItem, Payload: []byte(`{"project_id":"orphan","id":"T-1","title":"No project row","status":"Ready"}`)},
	} {
		tx, err := e.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := StoreBatchItem(tx, testWork, e.device, it, e.now); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	list, err := MacProjects(e.db, testCfg)
	if err != nil || len(list) != 0 {
		t.Fatalf("listed %+v, %v", list, err)
	}
}

// syncEnv is a Mac and a server with the real ingest, for withdraw tests.
type syncEnv struct {
	e   *serverEnv
	mac *state.DB
	c   *Client
}

func newSyncEnv(t *testing.T) *syncEnv {
	t.Helper()
	e := newServerEnv(t)
	e.srv.Ingest = func(tx *sql.Tx, device string, it BatchItem) error {
		return StoreBatchItem(tx, testWork, device, it, e.now)
	}
	mac := newDB(t)
	c := newClient(t, mac, e.ts.URL, e.token)
	c.Now = func() time.Time { return e.now }
	return &syncEnv{e: e, mac: mac, c: c}
}

// cycle runs one export cycle of a fresh Exporter (as after a restart) and
// pushes it.
func (s *syncEnv) cycle(t *testing.T) {
	t.Helper()
	x := &Exporter{DB: s.mac, Cfg: s.c.Cfg, Sink: s.c.Outbox, Now: s.c.Now, Prices: s.c.Prices}
	if err := x.Export(); err != nil {
		t.Fatal(err)
	}
	if err := s.c.Push(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// rowsOf counts the server's sat_state rows of a project's local id.
func (s *syncEnv) rowsOf(t *testing.T, localID string) map[string]int {
	t.Helper()
	rows, err := s.e.db.Query(`SELECT kind, COUNT(*) FROM sat_state WHERE json_extract(payload, '$.project_id') = ? GROUP BY kind`, localID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		_ = rows.Scan(&k, &n)
		out[k] = n
	}
	return out
}

func addMacRun(t *testing.T, db *state.DB, p projects.Project, id string, started time.Time) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, usd, cap_usd)
		VALUES (?, ?, 'T-1', 'claude', 'm', 's', 'baton/T-1-x', 'main', '/w', 'review', ?, 1, 3)`, id, p.ID, started.Unix()); err != nil {
		t.Fatal(err)
	}
}

// Upgrade: an older Mac build sent a work project with uploads on and
// kept no record of what it exported. Uploads are now off; after one export
// cycle of this build the server holds nothing of the project.
func TestWithdrawAfterUpgrade(t *testing.T) {
	s := newSyncEnv(t)
	shop := addProject(t, s.mac, "shop-backend", "work")
	addItem(t, s.mac, shop, backlog.Item{Status: backlog.Ready, Title: "Secret shop feature"})
	addMacRun(t, s.mac, shop, "r-shop", s.e.now)
	if err := SetUpload(s.mac, testCfg, shop, true); err != nil {
		t.Fatal(err)
	}
	s.cycle(t)
	if got := s.rowsOf(t, shop.ID); got[KindProject] != 1 || got[KindRun] != 1 {
		t.Fatalf("before: %v", got)
	}
	// What an older build leaves: no export record.
	if _, err := s.mac.Exec(`DELETE FROM settings WHERE key = ?`, keyExported); err != nil {
		t.Fatal(err)
	}
	if err := SetUpload(s.mac, testCfg, shop, false); err != nil {
		t.Fatal(err)
	}
	s.cycle(t)
	if got := s.rowsOf(t, shop.ID); len(got) != 0 {
		t.Fatalf("server still holds %v of the work project", got)
	}
	runs, _ := MacRuns(s.e.db, testCfg, time.Time{})
	if len(runs) != 0 {
		t.Fatalf("MacRuns = %+v", runs)
	}
}

// The server shows a satellite run only with a project row that is not a
// work project with uploads off, or for a project moved to the server.
func TestMacRunsGuard(t *testing.T) {
	e := newServerEnv(t)
	put := func(kind, payload string) {
		t.Helper()
		tx, err := e.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := StoreBatchItem(tx, testWork, e.device, BatchItem{Kind: kind, Payload: []byte(payload)}, e.now); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	put(KindProject, `{"project_id":"shop","name":"shop","profile":"work","upload":false}`)
	put(KindRun, `{"project_id":"shop","project":"shop","run_id":"r1","summary":"Secret","files":[{"path":"a.go"}],"started":1}`)
	put(KindRun, `{"project_id":"orphan","project":"orphan","run_id":"r2","started":1}`)
	put(KindProject, `{"project_id":"gamma","name":"gamma","profile":"private"}`)
	put(KindRun, `{"project_id":"gamma","project":"gamma","run_id":"r3","started":1}`)
	put(KindRun, `{"project_id":"moved","project":"moved","run_id":"r4","started":1}`)
	if _, err := e.db.Exec(`INSERT INTO project_keys (key, device, local_id, project_id) VALUES (?, ?, 'moved', 'p-srv')`, e.device+"/moved", e.device); err != nil {
		t.Fatal(err)
	}
	runs, err := MacRuns(e.db, testCfg, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range runs {
		got = append(got, r.RunID+":"+r.ProjectID)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "r3:,r4:p-srv" {
		t.Fatalf("shown runs %v", got)
	}
}

// Moving a project to the server keeps the Mac's run history: the withdraw
// drops the project, items and gates only, and the runs show under the
// server's project.
func TestWithdrawMovedKeepsRuns(t *testing.T) {
	s := newSyncEnv(t)
	gamma := addProject(t, s.mac, "gamma", "private")
	addItem(t, s.mac, gamma, backlog.Item{Status: backlog.Ready, Title: "gamma item"})
	addMacRun(t, s.mac, gamma, "r-gamma", s.e.now)
	s.cycle(t)
	if got := s.rowsOf(t, gamma.ID); got[KindRun] != 1 || got[KindItem] != 1 {
		t.Fatalf("before: %v", got)
	}
	// The home move: the server clones it and binds the key; the Mac
	// records the new home.
	if _, err := s.e.db.Exec(`UPDATE project_keys SET project_id = 'p-srv' WHERE key = ?`, s.e.device+"/"+gamma.ID); err != nil {
		t.Fatal(err)
	}
	homeOnServer(t, s.mac, gamma, "baton/gamma")
	s.cycle(t)
	if got := s.rowsOf(t, gamma.ID); got[KindRun] != 1 || got[KindItem] != 0 || got[KindProject] != 0 {
		t.Fatalf("after the move: %v", got)
	}
	runs, err := MacRuns(s.e.db, testCfg, time.Time{})
	if err != nil || len(runs) != 1 || runs[0].RunID != "r-gamma" || runs[0].ProjectID != "p-srv" {
		t.Fatalf("MacRuns = %+v, %v", runs, err)
	}
	var keys int
	_ = s.e.db.QueryRow(`SELECT COUNT(*) FROM project_keys WHERE project_id = 'p-srv'`).Scan(&keys)
	if keys != 1 {
		t.Fatal("the moved project's key was dropped")
	}
}

// A queued command is reused only when it is the newest pending one for
// its target and identical: pause, resume, pause queues three commands (the
// Mac ends paused), a double click queues one.
func TestQueueCommandKeepsLastChoice(t *testing.T) {
	e := newServerEnv(t)
	q := func(action string) (string, bool) {
		t.Helper()
		id, reused, err := e.srv.QueueCommand(e.device, e.device+"/", CmdDispatch, CommandPayload{Action: action})
		if err != nil {
			t.Fatal(err)
		}
		return id, reused
	}
	p1, _ := q("pause")
	if id, reused := q("pause"); !reused || id != p1 {
		t.Fatal("double click queued a second pause")
	}
	q("resume")
	if _, reused := q("pause"); reused {
		t.Fatal("pause after resume reused the first pause: the Mac would end resumed")
	}
	var actions []string
	rows, err := e.db.Query(`SELECT json_extract(payload, '$.action') FROM sat_commands ORDER BY created, rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var a string
		_ = rows.Scan(&a)
		actions = append(actions, a)
	}
	if strings.Join(actions, ",") != "pause,resume,pause" {
		t.Fatalf("queued %v", actions)
	}
}
