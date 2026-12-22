package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/config"
	"baton/internal/credentials"
	"baton/internal/dispatch"
	"baton/internal/satellite"
)

// satelliteCfg is a satellite config in root; the server URL is a closed
// loopback port, so the loops only fail to connect.
func satelliteCfg(root string, headless bool) config.Config {
	c := config.Default()
	c.Role = config.RoleSatellite
	c.DataDir = filepath.Join(root, "data")
	c.VaultPath = filepath.Join(root, "vault")
	c.BatonRepo = filepath.Join(root, "none")
	c.Roots = nil
	c.Satellite = config.SatelliteCfg{ServerURL: "http://127.0.0.1:1", Device: "mac", Headless: headless}
	return c
}

// TestBuildServeHeadless: headless only drops the HTTP listener (cmdServe);
// the assembled serve is the satellite's: dispatcher loop, satellite loops,
// and recovery of interrupted runs at start.
func TestBuildServeHeadless(t *testing.T) {
	for _, headless := range []bool{false, true} {
		t.Run(map[bool]string{false: "with UI", true: "headless"}[headless], func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("HOME", filepath.Join(root, "home"))
			cfg := satelliteCfg(root, headless)
			if err := config.Validate(cfg); err != nil {
				t.Fatal(err)
			}
			e := openTestEnv(t, cfg)
			// A run left "running" by a serve that died an hour ago.
			if _, err := e.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started)
				VALUES ('r-1', 'gone', 'T-1', 'claude', 'sonnet', 's', 'agent/T-1', 'main', '', 'running', ?)`, time.Now().Add(-time.Hour).Unix()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sv, err := buildServe(ctx, e, slog.New(slog.NewTextHandler(io.Discard, nil)), 7420, serveDeps{Creds: credentials.NewMemory()})
			if err != nil {
				t.Fatal(err)
			}
			// loop, agentLoop, dispatchLoop + push, poll, watchdog, export.
			if len(sv.loops) != 7 || sv.client == nil || sv.exporter == nil || sv.d == nil {
				t.Fatalf("loops = %d, client %v, exporter %v", len(sv.loops), sv.client != nil, sv.exporter != nil)
			}
			var st string
			if err := e.db.QueryRow(`SELECT state FROM runs WHERE id = 'r-1'`).Scan(&st); err != nil || st != dispatch.StateFailed {
				t.Fatalf("interrupted run state = %q, %v; want failed", st, err)
			}
		})
	}
}

// TestHeadlessRunCommandReachesDispatcher: on a headless Mac the server's
// run command still goes to the dispatcher (here refused because the item
// does not exist, not because there is no dispatcher).
func TestHeadlessRunCommandReachesDispatcher(t *testing.T) {
	x := newE2E(t)
	x.macEnv.cfg.Satellite.Headless = true
	if err := config.Validate(x.macEnv.cfg); err != nil {
		t.Fatal(err)
	}
	mac, err := buildServe(x.ctx, x.macEnv, slog.New(slog.NewTextHandler(io.Discard, nil)), 0,
		serveDeps{Creds: x.mac.client.Creds, HTTP: x.mac.client.HTTP})
	if err != nil {
		t.Fatal(err)
	}
	pl, _ := json.Marshal(satellite.CommandPayload{Item: "T-99"})
	_, err = mac.client.Apply(satellite.Command{ID: "c-1", ProjectKey: "mac/" + x.gamma.ID, Kind: satellite.CmdRun, Payload: pl})
	if err == nil || strings.Contains(err.Error(), "no dispatcher") {
		t.Fatalf("run of a missing item on a headless Mac: %v, want the dispatcher's refusal", err)
	}
}

func TestLockServe(t *testing.T) {
	dir := t.TempDir()
	release, err := lockServe(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockServe(dir); err == nil || !strings.Contains(err.Error(), "another baton serve") {
		t.Fatalf("second lock: %v, want refusal", err)
	}
	release()
	again, err := lockServe(dir)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	again()
}

// lockedBuffer is a log sink the loops may write to concurrently.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestRunHeadlessLogsAndStops: the headless serve logs one start line,
// runs its loops and returns when the context ends.
func TestRunHeadlessLogsAndStops(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	e := openTestEnv(t, satelliteCfg(root, true))
	var buf lockedBuffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	ctx, cancel := context.WithCancel(context.Background())
	sv, err := buildServe(ctx, e, log, 0, serveDeps{Creds: credentials.NewMemory(), Interval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		runHeadless(ctx, sv, log)
		close(done)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("runHeadless did not return after cancel")
	}
	sv.close(log)
	if n := strings.Count(buf.String(), "runs headless"); n != 1 {
		t.Fatalf("headless start lines = %d, want 1:\n%s", n, buf.String())
	}
}

func TestServeMode(t *testing.T) {
	sat := satelliteCfg("/x", false)
	head := satelliteCfg("/x", true)
	srv := config.Default()
	srv.Role, srv.Server.PublicHost = config.RoleServer, "ai.example.com"
	for _, tc := range []struct {
		name string
		cfg  config.Config
		want string
	}{
		{"local", config.Default(), "local: UI on 127.0.0.1:7420"},
		{"satellite", sat, "satellite: UI on 127.0.0.1:7420, dispatcher on"},
		{"headless", head, "satellite, headless: no local UI"},
		{"server", srv, "server: UI on 127.0.0.1:7420 behind ai.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := serveMode(tc.cfg); !strings.HasPrefix(got, tc.want) {
				t.Fatalf("serveMode = %q, want prefix %q", got, tc.want)
			}
		})
	}
}
