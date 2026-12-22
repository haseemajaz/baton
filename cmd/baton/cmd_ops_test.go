package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"baton/internal/alerts"
	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/dispatch"
	"baton/internal/events"
	"baton/internal/health"
	"baton/internal/notify"
	"baton/internal/settings"
	"baton/internal/state"
)

func opsEnv(t *testing.T) *env {
	t.Helper()
	db, err := state.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg := config.Default()
	cfg.Role = config.RoleServer
	return &env{cfg: cfg, db: db}
}

func TestRunAlertRecordsEvenWithoutTelegram(t *testing.T) {
	e := opsEnv(t)
	svc := alerts.Service{DB: e.db, Send: notify.SenderFunc(func(_, _ string) error { return errors.New("telegram: bot token not set") })}
	var out bytes.Buffer
	if code := runAlert(svc, "baton-backup.service", "", false, &out); code != 0 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	act, _ := alerts.Active(e.db)
	if len(act) != 1 || act[0].Name != "unit:baton-backup.service" || !strings.Contains(act[0].Message, "baton-backup failed") {
		t.Fatalf("active = %+v", act)
	}
	evs, _ := events.List(e.db, time.Time{}, 0)
	if len(evs) != 1 || evs[0].Kind != "alert" {
		t.Fatalf("events = %+v", evs)
	}
	out.Reset()
	if code := runAlert(svc, "baton-backup.service", "", true, &out); code != 0 || !strings.Contains(out.String(), "cleared") {
		t.Fatalf("clear: %d %s", code, out.String())
	}
	if act, _ := alerts.Active(e.db); len(act) != 0 {
		t.Fatalf("still active: %+v", act)
	}
}

func TestAlertUnitArgument(t *testing.T) {
	for _, bad := range []string{"", "a b", "x;rm", strings.Repeat("a", 101), "../x"} {
		if code := cmdAlert([]string{"--unit", bad}, &bytes.Buffer{}); code != 2 {
			t.Errorf("--unit %q: exit %d, want 2", bad, code)
		}
	}
}

func okDeps() health.Deps {
	return health.Deps{
		Unit: func(context.Context, string) (health.UnitState, error) {
			return health.UnitState{Load: "loaded", Active: "active"}, nil
		},
		Disk:         func(p string) (float64, uint64, error) { return 10, uint64(len(p)), nil },
		Healthz:      func(context.Context) error { return nil },
		NewestBackup: func() (time.Time, bool, error) { return time.Time{}, false, nil },
		Now:          time.Now,
		Sleep:        func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}
}

func TestRunHealthStateChanges(t *testing.T) {
	e := opsEnv(t)
	var sent int
	svc := alerts.Service{DB: e.db, Send: notify.SenderFunc(func(_, _ string) error { sent++; return nil })}
	deps := okDeps()
	run := func(dry bool) string {
		var out bytes.Buffer
		if code := runHealth(context.Background(), e.cfg, svc, deps, dry, &out); code != 0 {
			t.Fatalf("exit %d: %s", code, out.String())
		}
		return out.String()
	}
	if got := run(false); got != "ok\n" {
		t.Fatalf("healthy: %q", got)
	}
	deps.Disk = func(p string) (float64, uint64, error) { return 96, 1, nil }
	if got := run(true); !strings.Contains(got, "problem disk:/") || sent != 0 {
		t.Fatalf("dry run: %q sent %d", got, sent)
	}
	if act, _ := alerts.Active(e.db); len(act) != 0 {
		t.Fatal("a dry run records nothing")
	}
	for range 3 {
		run(false)
	}
	if act, _ := alerts.Active(e.db); len(act) != 1 || sent != 1 {
		t.Fatalf("three bad runs: %d alerts, %d messages", len(act), sent)
	}
	deps = okDeps()
	if got := run(false); !strings.Contains(got, "1 cleared") || sent != 2 {
		t.Fatalf("recovery: %q sent %d", got, sent)
	}
}

// The OnFailure alert of a unit is cleared by the next healthy check.
func TestHealthClearsOnFailureAlert(t *testing.T) {
	e := opsEnv(t)
	svc := alerts.Service{DB: e.db}
	if code := runAlert(svc, "baton-weekly.service", "", false, &bytes.Buffer{}); code != 0 {
		t.Fatal("alert failed")
	}
	if code := runHealth(context.Background(), e.cfg, svc, okDeps(), false, &bytes.Buffer{}); code != 0 {
		t.Fatal("health failed")
	}
	if act, _ := alerts.Active(e.db); len(act) != 0 {
		t.Fatalf("the unit is healthy again, the alert must go: %+v", act)
	}
}

func TestRunPrune(t *testing.T) {
	e := opsEnv(t)
	now := time.Now()
	for _, ts := range []int64{now.AddDate(0, 0, -200).Unix(), now.Unix()} {
		if _, err := e.db.Exec(`INSERT INTO events (ts, kind, text) VALUES (?, 'k', 't')`, ts); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if code := runPrune(e, 90, now, &out); code != 0 || !strings.Contains(out.String(), "pruned 1 events") {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	var n int
	_ = e.db.QueryRow(`SELECT count(*) FROM events WHERE kind = 'k'`).Scan(&n)
	var rec int
	_ = e.db.QueryRow(`SELECT count(*) FROM events WHERE kind = 'retention'`).Scan(&rec)
	if n != 1 || rec != 1 {
		t.Fatalf("kept %d, retention events %d", n, rec)
	}
	out.Reset()
	if code := runPrune(e, 0, now, &out); code != 0 || !strings.Contains(out.String(), "nothing deleted") {
		t.Fatalf("retention off: %d %s", code, out.String())
	}
}

// unit:baton-health.service is raised when a health run fails (OnFailure=); the next
// healthy run must clear it, so the unit is one of the failed-state units it watches.
func TestHealthClearsItsOwnFailureAlert(t *testing.T) {
	e := opsEnv(t)
	svc := alerts.Service{DB: e.db}
	if code := runAlert(svc, "baton-health.service", "", false, &bytes.Buffer{}); code != 0 {
		t.Fatal("alert failed")
	}
	if code := runHealth(context.Background(), e.cfg, svc, okDeps(), false, &bytes.Buffer{}); code != 0 {
		t.Fatal("health failed")
	}
	if act, _ := alerts.Active(e.db); len(act) != 0 {
		t.Fatalf("a healthy baton-health must clear its alert: %+v", act)
	}
}

// A slow crash loop: the unit is active whenever looked at, but NRestarts grows between runs.
// The counts are kept in the database between runs; the alert clears when growth stops.
func TestRunHealthRestartGrowthAcrossRuns(t *testing.T) {
	e := opsEnv(t)
	var sent []string
	svc := alerts.Service{DB: e.db, Send: notify.SenderFunc(func(_, body string) error { sent = append(sent, body); return nil })}
	restarts := 5
	deps := okDeps()
	deps.Unit = func(_ context.Context, name string) (health.UnitState, error) {
		st := health.UnitState{Load: "loaded", Active: "active", Restarts: 0}
		if name == "cloudflared.service" {
			st.Restarts = restarts
		}
		return st, nil
	}
	run := func() {
		if code := runHealth(context.Background(), e.cfg, svc, deps, false, &bytes.Buffer{}); code != 0 {
			t.Fatalf("exit %d", code)
		}
	}
	run() // baseline
	restarts += 4
	run()
	act, _ := alerts.Active(e.db)
	if len(act) != 1 || act[0].Name != "unit:cloudflared.service:restarts" || !strings.Contains(act[0].Message, "restarted 4 times") {
		t.Fatalf("alerts = %+v", act)
	}
	run() // one quiet run: the alert stays, nothing is sent again
	if act, _ := alerts.Active(e.db); len(act) != 1 || len(sent) != 1 {
		t.Fatalf("after one quiet run: %+v %v", act, sent)
	}
	run() // two quiet runs: recovered
	if act, _ := alerts.Active(e.db); len(act) != 0 || len(sent) != 2 || !strings.Contains(sent[1], "recovered") {
		t.Fatalf("after growth stopped: %+v %v", act, sent)
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// telegramClient answers every request with ok and records the chat IDs sent to.
func telegramClient(chats *[]string) *http.Client {
	return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		var body struct {
			Chat string `json:"chat_id"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		*chats = append(*chats, body.Chat)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`)), Header: http.Header{}}, nil
	})}
}

func TestDirectSender(t *testing.T) {
	newCfg := func(chat string) config.Config {
		cfg := config.Default()
		cfg.Role = config.RoleServer
		cfg.DataDir = t.TempDir()
		cfg.Server.TelegramChat = chat
		return cfg
	}
	creds := func(token bool) credentials.Store {
		m := credentials.NewMemory()
		if token {
			if err := m.Set("telegram-token", "123:abc"); err != nil {
				t.Fatal(err)
			}
		}
		return m
	}

	t.Run("chat set in the UI is read from the database without opening it for writing", func(t *testing.T) {
		cfg := newCfg("")
		db, err := state.Open(cfg.StatePath())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO connectors (name, kind, config, status) VALUES ('telegram', 'telegram', '{"chat_id":"777"}', 'ok')`); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		var chats []string
		if err := directSender(cfg, creds(true), telegramClient(&chats)).Send("t", "b"); err != nil || len(chats) != 1 || chats[0] != "777" {
			t.Fatalf("err %v chats %v", err, chats)
		}
	})
	t.Run("no database: the chat from the config", func(t *testing.T) {
		var chats []string
		if err := directSender(newCfg("111"), creds(true), telegramClient(&chats)).Send("t", "b"); err != nil || len(chats) != 1 || chats[0] != "111" {
			t.Fatalf("err %v chats %v", err, chats)
		}
	})
	t.Run("a damaged database falls back to the config's chat", func(t *testing.T) {
		cfg := newCfg("111")
		if err := os.WriteFile(cfg.StatePath(), []byte("this is not a database"), 0o600); err != nil {
			t.Fatal(err)
		}
		var chats []string
		if err := directSender(cfg, creds(true), telegramClient(&chats)).Send("t", "b"); err != nil || len(chats) == 0 || chats[len(chats)-1] != "111" {
			t.Fatalf("err %v chats %v", err, chats)
		}
	})
	t.Run("no token", func(t *testing.T) {
		var chats []string
		err := directSender(newCfg("111"), creds(false), telegramClient(&chats)).Send("t", "b")
		if err == nil || !strings.Contains(err.Error(), "token") || len(chats) != 0 {
			t.Fatalf("err %v chats %v", err, chats)
		}
	})
	t.Run("another channel only: a line without details", func(t *testing.T) {
		m := credentials.NewMemory()
		if err := m.Set("ntfy-url", "https://ntfy.example.com/topic"); err != nil {
			t.Fatal(err)
		}
		var body string
		hc := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			body = r.URL.Host + " " + string(b)
			return &http.Response{StatusCode: 200, Body: http.NoBody, Header: http.Header{}}, nil
		})}
		if err := directSender(newCfg(""), m, hc).Send("t", "payroll failed"); err != nil || !strings.HasPrefix(body, "ntfy.example.com ") || strings.Contains(body, "payroll") {
			t.Fatalf("err %v body %q", err, body)
		}
	})
	t.Run("no chat anywhere", func(t *testing.T) {
		var chats []string
		if err := directSender(newCfg(""), creds(true), telegramClient(&chats)).Send("t", "b"); err == nil || len(chats) != 0 {
			t.Fatalf("err %v chats %v", err, chats)
		}
	})
}

// A broken database: the alert still goes out, the exit status says it was not recorded,
// and a timer calling again within the hour does not send it again.
func TestAlertMainWithBrokenDatabase(t *testing.T) {
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.DataDir = t.TempDir()
	if err := os.Mkdir(cfg.StatePath(), 0o700); err != nil { // a directory where the database should be
		t.Fatal(err)
	}
	var direct, viaDB int
	w := alertWiring{
		Sender: func(*state.DB) notify.Sender {
			return notify.SenderFunc(func(_, _ string) error { viaDB++; return nil })
		},
		Direct: notify.SenderFunc(func(_, _ string) error { direct++; return nil }),
	}
	for i := range 3 {
		if code := alertMain(cfg, "baton-health.service", "", false, w, &bytes.Buffer{}); code != 1 {
			t.Fatalf("call %d: exit %d, want 1 (not recorded)", i, code)
		}
	}
	if direct != 1 || viaDB != 0 {
		t.Fatalf("3 calls in a row sent %d direct and %d through the database, want 1 and 0", direct, viaDB)
	}
	if _, err := os.Stat(alerts.DefaultThrottlePath(cfg.DataDir)); err != nil {
		t.Fatalf("throttle state: %v", err)
	}
}

func TestAlertMainWithDatabase(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	var n int
	w := alertWiring{Sender: func(*state.DB) notify.Sender {
		return notify.SenderFunc(func(_, _ string) error { n++; return nil })
	}}
	for range 2 {
		if code := alertMain(cfg, "baton.service", "", false, w, &bytes.Buffer{}); code != 0 {
			t.Fatalf("exit %d", code)
		}
	}
	if n != 2 {
		t.Fatalf("recorded alerts are not throttled: %d", n)
	}
}

// A database that cannot keep the restart counts (full disk, locked) must not keep a
// problem from being reported: the alert still goes out and the exit status is non-zero.
func TestRunHealthReportsEvenWhenStateCannotBeWritten(t *testing.T) {
	e := opsEnv(t)
	if _, err := e.db.Exec(`DROP TABLE settings`); err != nil { // settings.Set now fails
		t.Fatal(err)
	}
	var sent []string
	svc := alerts.Service{DB: e.db, Send: notify.SenderFunc(func(_, body string) error { sent = append(sent, body); return nil })}
	deps := okDeps()
	deps.Disk = func(string) (float64, uint64, error) { return 96, 1, nil }
	var out bytes.Buffer
	if code := runHealth(context.Background(), e.cfg, svc, deps, false, &out); code != 1 {
		t.Fatalf("exit %d, want 1 (state not kept)", code)
	}
	if len(sent) != 1 || !strings.Contains(sent[0], "full") {
		t.Fatalf("the disk alert must go out: %v", sent)
	}
	if act, _ := alerts.Active(e.db); len(act) != 1 {
		t.Fatalf("and be recorded: %+v", act)
	}
	if !strings.Contains(out.String(), "1 raised") {
		t.Fatalf("out = %q", out.String())
	}
}

// A send that failed may still have arrived: it is not repeated to another chat.
func TestDirectSenderDoesNotResendAfterFailedSend(t *testing.T) {
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.DataDir = t.TempDir()
	cfg.Server.TelegramChat = "111"
	db, err := state.Open(cfg.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO connectors (name, kind, config, status) VALUES ('telegram', 'telegram', '{"chat_id":"777"}', 'ok')`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	m := credentials.NewMemory()
	_ = m.Set("telegram-token", "123:abc")
	var bodies []string
	hc := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(`{"description":"boom"}`)), Header: http.Header{}}, nil
	})}
	if err := directSender(cfg, m, hc).Send("t", "b"); err == nil {
		t.Fatal("the failure must be returned")
	}
	if len(bodies) != 1 || !strings.Contains(bodies[0], `"777"`) {
		t.Fatalf("one attempt, to the stored chat: %v", bodies)
	}
}

func TestOpenReadOnlyNeverCreatesTheDatabase(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.sqlite")
	if db, err := openReadOnly(p); err == nil {
		_ = db.Close()
		t.Fatal("a missing database must not open")
	}
	for _, f := range []string{p, p + "-wal", p + "-shm"} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("%s was created (err %v)", f, err)
		}
	}
	if storedChat(p) != "" {
		t.Fatal("no database, no chat")
	}
}

// The deep checks read the heartbeats the serve process keeps in the database.
func TestDeepDepsReadTheHeartbeats(t *testing.T) {
	e := opsEnv(t)
	d := deepDeps(e.cfg, e.db)
	if _, ok := d.DispatchTick(); ok {
		t.Fatal("a tick before any tick")
	}
	if _, fails, found := d.ForgejoSync(); found || fails != 0 {
		t.Fatalf("sync state before any round: found %v fails %d", found, fails)
	}
	now := time.Unix(1_800_000_000, 0)
	d2 := &dispatch.Dispatcher{DB: e.db, Now: func() time.Time { return now }}
	d2.Beat()
	if got, ok := d.DispatchTick(); !ok || !got.Equal(now) {
		t.Fatalf("tick %v %v", got, ok)
	}
	// Rounds: a failure counts, a success resets and remembers when.
	recordSyncRound(e.db, now, errors.New("forgejo down"))
	recordSyncRound(e.db, now, errors.New("forgejo down"))
	if _, fails, found := d.ForgejoSync(); !found || fails != 2 {
		t.Fatalf("after two failures: found %v fails %d", found, fails)
	}
	recordSyncRound(e.db, now.Add(time.Minute), nil)
	if at, fails, found := d.ForgejoSync(); !found || fails != 0 || !at.Equal(now.Add(time.Minute)) {
		t.Fatalf("after a success: %v %d %v", at, fails, found)
	}
	if _, _, found := d.TelegramPoll(); found {
		t.Fatal("a Telegram state before the poller ever ran")
	}
	if err := d.RunnerAlive(context.Background()); err == nil {
		t.Fatal("a runner answered on the default socket of a test machine")
	}
	if ids, err := d.OverdueRuns(now, time.Minute); err != nil || len(ids) != 0 {
		t.Fatalf("%v %v", ids, err)
	}
	s := healthSettings(e.cfg)
	if !s.Deep.Runner || s.Deep.DispatcherStale != 10*time.Minute || s.Deep.RunOverdue != 30*time.Minute || s.Deep.SyncLag != 30*time.Minute || s.Deep.PushFailures != 3 {
		t.Fatalf("deep settings %+v", s.Deep)
	}
}

// A recovered panic's alert stays a day in the strip and then goes quietly; other alerts stay.
func TestRunHealthExpiresOldPanicAlerts(t *testing.T) {
	e := opsEnv(t)
	var sent int
	svc := alerts.Service{DB: e.db, Send: notify.SenderFunc(func(_, _ string) error { sent++; return nil })}
	old := time.Now().Add(-48 * time.Hour).Unix()
	for _, name := range []string{"panic:http-handler", "manual:note"} {
		if _, err := e.db.Exec(`INSERT INTO ops_alerts (name, message, since, updated) VALUES (?, 'x', ?, ?)`, name, old, old); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if code := runHealth(context.Background(), e.cfg, svc, okDeps(), false, &out); code != 0 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	act, _ := alerts.Active(e.db)
	if len(act) != 1 || act[0].Name != "manual:note" {
		t.Fatalf("active %+v, want only the manual alert", act)
	}
}

// `baton prune` applies the whole retention policy; a satellite folds only usage it has sent.
func TestRunPruneFoldsUsageAndPrunesBigTables(t *testing.T) {
	e := opsEnv(t)
	now := time.Now()
	old := now.AddDate(0, 0, -60).Unix()
	for i := range 4 {
		if _, err := e.db.Exec(`INSERT INTO usage (tool, session, msg_key, project_id, model, ts, input) VALUES ('claude', 's', ?, 'p', 'opus', ?, 10)`,
			"m"+strconv.Itoa(i), old+int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = e.db.Exec(`INSERT INTO gate_runs (ts, project_id, mode, check_name, ok, blocking, skipped) VALUES (?, 'p', 'full', 'go', 1, 1, 0)`, now.AddDate(0, 0, -100).Unix())
	_, _ = e.db.Exec(`INSERT INTO gate_runs (ts, project_id, mode, check_name, ok, blocking, skipped) VALUES (?, 'p', 'full', 'go', 1, 1, 0)`, now.Unix())
	var out bytes.Buffer
	if code := runPrune(e, 90, now, &out); code != 0 || !strings.Contains(out.String(), "3 usage rows folded") || !strings.Contains(out.String(), "1 gate_runs") {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	var n, in int
	_ = e.db.QueryRow(`SELECT count(*), sum(input) FROM usage`).Scan(&n, &in)
	if n != 1 || in != 40 {
		t.Fatalf("usage rows %d sum %d, want 1 and 40", n, in)
	}
	// A satellite whose export has not started folds nothing; once it has, only what it sent.
	e.cfg.Role = config.RoleSatellite
	if p := retentionPolicy(e, 90); p.UsageRowidLimit != -1 {
		t.Fatalf("limit %d before any export, want -1", p.UsageRowidLimit)
	}
	_ = settings.Set(e.db, "sat_export_usage_rowid", "7")
	if p := retentionPolicy(e, 90); p.UsageRowidLimit != 7 || p.OutboxMax != 50000 || p.UsageRollupDays != 30 {
		t.Fatalf("policy %+v", p)
	}
	e.cfg.Role = config.RoleServer
	if p := retentionPolicy(e, 90); p.UsageRowidLimit != 0 {
		t.Fatalf("a server folds all of it: limit %d", p.UsageRowidLimit)
	}
}

// The names kept out of the notification channels are those of the work projects registered here.
func TestWorkNames(t *testing.T) {
	e := opsEnv(t)
	e.cfg = config.Default()
	e.cfg.WorkProfileName = "acme"
	for _, p := range [][2]string{{"payroll", "acme"}, {"blog", "private"}} {
		if _, err := e.db.Exec(`INSERT INTO projects (id, name, path, profile) VALUES (?, ?, ?, ?)`, p[0], p[0], "/x/"+p[0], p[1]); err != nil {
			t.Fatal(err)
		}
	}
	names, err := workNames(e.db, e.cfg)()
	if err != nil || len(names) != 1 || names[0] != "payroll" {
		t.Fatalf("names %v, err %v", names, err)
	}
}
