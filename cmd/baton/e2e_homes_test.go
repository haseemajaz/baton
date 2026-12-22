package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"baton/internal/actions"
	"baton/internal/auth"
	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/dispatch"
	"baton/internal/satellite"
	"baton/internal/state"
)

// macWeb sends a write to the Mac's own UI (loopback, no Access).
func (x *e2e) macWeb(method, path, body string) (int, string) {
	x.t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:7420"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	x.mac.handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// TestE2EMovedProjectAgentsHeld: after a home move the Mac neither runs the
// project's agents nor writes its backlog, and the server does not start
// the @agent items that came along until the owner's browser session allows
// agents; the device's credentials cannot.
func TestE2EMovedProjectAgentsHeld(t *testing.T) {
	x := newE2E(t)
	if _, err := actions.Add(actions.Deps{DB: x.macEnv.db}, x.gamma, backlog.Item{Kind: backlog.KindTask, Title: "Agent work", Status: backlog.Ready, Owner: "agent", Size: "s"}); err != nil {
		t.Fatal(err)
	}
	gitIn(t, x.gamma.Path, "commit", "-q", "-am", "backlog: T-1 added")
	x.moveHome()

	// The Mac: no dispatch, no backlog writes for gamma.
	if started, err := x.mac.d.Tick(x.ctx); err != nil || len(started) != 0 {
		t.Fatalf("the Mac dispatched a server-homed project: %+v %v", started, err)
	}
	if _, err := x.mac.d.RunNow(x.ctx, x.gamma.ID, "T-1"); err == nil || !strings.Contains(err.Error(), "homed on the server") {
		t.Fatalf("Mac RunNow = %v", err)
	}
	if code, body := x.macWeb("POST", "/api/items", `{"project":"`+x.gamma.ID+`","title":"local"}`); code != http.StatusConflict || !strings.Contains(body, "homed on the server") {
		t.Fatalf("Mac UI add: %d %s", code, body)
	}
	if err := x.macEnv.refuseHomed(x.gamma.ID); err == nil {
		t.Fatal("the Mac CLI would write a server-homed backlog")
	}

	// The server: held until the owner allows it.
	if started, err := x.srv.d.Tick(x.ctx); err != nil || len(started) != 0 {
		t.Fatalf("the VM started agents of a freshly moved project: %+v %v", started, err)
	}
	if code, body := x.browser("GET", "/api/projects/"+x.srvGamma.ID, ""); code != 200 || !strings.Contains(body, `"dispatch_hold":true`) {
		t.Fatalf("detail: %d %s", code, body)
	}
	path := "/api/projects/" + x.srvGamma.ID + "/dispatch-hold"
	if code, body := x.device("POST", path, `{"hold":false}`); code != http.StatusForbidden {
		t.Fatalf("device token released the hold: %d %s", code, body)
	}
	if h, _ := satellite.GetHome(x.srvEnv.db, x.srvGamma.ID); !h.DispatchHold {
		t.Fatal("hold gone after a device request")
	}
	// Allowing agents is authority to run work on the VM: a TOTP session is refused, a passkey session
	// (the owner's) allows it (T-43).
	totpCookie := x.cookie
	if code, body := x.browser("POST", path, `{"hold":false}`); code != http.StatusForbidden || !strings.Contains(body, "passkey") {
		t.Fatalf("a TOTP session released the hold: %d %s", code, body)
	}
	pk, err := x.srv.auth.NewSessionVia("e2e browser", auth.MethodPasskey)
	if err != nil {
		t.Fatal(err)
	}
	x.cookie = pk
	defer func() { x.cookie = totpCookie }()
	if code, body := x.browser("POST", path, `{"hold":false}`); code != 200 {
		t.Fatalf("The owner's release: %d %s", code, body)
	}
	started, err := x.srv.d.Tick(x.ctx)
	if err != nil || len(started) != 1 || started[0].ProjectID != x.srvGamma.ID {
		t.Fatalf("after the release Tick started %+v %v", started, err)
	}
	x.srv.d.Wait()
}

// TestE2ESyncBeforeRunAndBranchRetry: a run on the VM starts from main as
// Forgejo has it, and the sync loop pushes an In-review agent branch that
// is missing on Forgejo.
func TestE2ESyncBeforeRunAndBranchRetry(t *testing.T) {
	x := newE2E(t)
	x.moveHome()
	if _, err := satellite.GetHome(x.srvEnv.db, x.srvGamma.ID); err != nil {
		t.Fatal(err)
	}
	// The owner pushes from the Mac after the move.
	if err := os.WriteFile(filepath.Join(x.gamma.Path, "fresh.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, x.gamma.Path, "add", "fresh.txt")
	gitIn(t, x.gamma.Path, "commit", "-q", "-m", "fresh")
	gitIn(t, x.gamma.Path, "push", "-q", "forgejo", "main")
	if code, body := x.browser("POST", "/api/items", `{"project":"`+x.srvGamma.ID+`","title":"Use fresh","size":"s"}`); code != 200 {
		t.Fatalf("add: %d %s", code, body)
	}
	it := itemIn(t, x.srvGamma, "Use fresh")
	if code, body := x.browser("POST", "/api/runs/"+x.srvGamma.ID+"/"+it.ID, "{}"); code != 200 {
		t.Fatalf("run: %d %s", code, body)
	}
	x.srv.d.Wait()
	run, err := dispatch.GetRun(x.srvEnv.db, x.srvGamma.ID, it.ID)
	if err != nil || run.State != dispatch.StateReview {
		t.Fatalf("run = %+v %v", run, err)
	}
	if _, err := os.Stat(filepath.Join(run.Worktree, "fresh.txt")); err != nil {
		t.Fatal("the run started from a stale main")
	}

	gitIn(t, x.bare(), "branch", "-D", run.Branch) // the push after the run "failed"
	if err := syncRound(x.ctx, x.srvEnv, x.srv.syncer, map[string]error{}, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, x.bare(), "branch", "--list", run.Branch); !strings.Contains(got, run.Branch) {
		t.Fatal("the sync loop did not push the missing agent branch")
	}
}

// TestE2EPoolCountsRunningRuns: each side's running runs count against the
// pool on the other side.
func TestE2EPoolCountsRunningRuns(t *testing.T) {
	x := newE2E(t)
	now := time.Now()
	for _, r := range []struct {
		db  *state.DB
		cap float64
	}{{x.srvEnv.db, 10}, {x.macEnv.db, 4}} {
		if _, err := r.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, started, usd, cap_usd)
			VALUES ('r-pool', 'p', 'T-1', 'claude', 'm', 's', 'baton/T-1', 'main', '/w', 'running', ?, 0, ?)`, now.Unix(), r.cap); err != nil {
			t.Fatal(err)
		}
	}
	if err := x.mac.client.Push(x.ctx); err != nil {
		t.Fatal(err)
	}
	today := now.Format("2006-01-02")
	if usd, _ := satellite.External(x.macEnv.db)(today); usd != 10 {
		t.Errorf("the Mac sees the VM's pool use $%v, want the running run's $10", usd)
	}
	if usd, _ := satellite.External(x.srvEnv.db)(today); usd != 4 {
		t.Errorf("the VM sees the Mac's pool use $%v, want $4", usd)
	}
}

// TestE2ETouchDirtyAtStart: uncommitted bookkeeping of a server-homed
// project (written before a crash) is scheduled for a commit at start.
func TestE2ETouchDirtyAtStart(t *testing.T) {
	x := newE2E(t)
	x.moveHome()
	if err := backlogAdd(x.srvEnv.db, x.srvGamma, "written before the crash"); err != nil {
		t.Fatal(err)
	}
	if x.srv.book.Pending(x.srvGamma.ID) {
		t.Fatal("pending before the start step")
	}
	x.srv.touchDirty(x.ctx, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if !x.srv.book.Pending(x.srvGamma.ID) {
		t.Fatal("dirty bookkeeping not scheduled at start")
	}
}

// TestServeAwaitsLoops: close waits for the loops to return before it runs
// the closers (a sync loop may be in the middle of a git command).
func TestServeAwaitsLoops(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	cfg := config.Default()
	cfg.DataDir = filepath.Join(root, "data")
	cfg.VaultPath = filepath.Join(root, "vault")
	cfg.BatonRepo = filepath.Join(root, "none")
	cfg.Roots = nil
	e := openTestEnv(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sv, err := buildServe(ctx, e, log, 7420, serveDeps{})
	if err != nil {
		t.Fatal(err)
	}
	var finished, closedEarly atomic.Bool
	sv.loops = append(sv.loops, func(ctx context.Context) {
		<-ctx.Done()
		time.Sleep(200 * time.Millisecond) // finishing a git command
		finished.Store(true)
	})
	sv.closers = append(sv.closers, func(context.Context) error {
		closedEarly.Store(!finished.Load())
		return nil
	})
	sv.start(ctx)
	cancel()
	sv.close(log)
	if !finished.Load() || closedEarly.Load() {
		t.Fatal("close did not wait for the loops")
	}
}
