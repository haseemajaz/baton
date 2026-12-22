package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/satellite"
)

// failOnceRunner fails its first run with a non-transient error (no
// automatic retry), then commits like commitRunner.
type failOnceRunner struct {
	mu     sync.Mutex
	n      int
	commit *commitRunner
}

func (r *failOnceRunner) Run(ctx context.Context, s dispatch.RunSpec) dispatch.RunResult {
	r.mu.Lock()
	r.n++
	first := r.n == 1
	r.mu.Unlock()
	if first {
		return dispatch.RunResult{Err: errors.New("claude exited with 1"), Summary: "Invalid API key"}
	}
	return r.commit.Run(ctx, s)
}

func TestRetryRoute(t *testing.T) {
	s, _ := newServer(t)
	fixedNow(s, time.Now())
	beta := gitProject(t, s)
	d, cr := withDispatcher(t, s)
	fr := &failOnceRunner{commit: cr}
	d.Runner = func(string) dispatch.Runner { return fr }
	h := s.Handler()

	if rec := do(t, h, "POST", "/api/runs/"+beta.ID+"/T-1/retry", "{}"); rec.Code != http.StatusConflict {
		t.Fatalf("retry of a Ready item: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "POST", "/api/runs/"+beta.ID+"/T-1", "{}"); rec.Code != http.StatusOK {
		t.Fatalf("run: %d %s", rec.Code, rec.Body)
	}
	d.Wait()
	if st := itemStatus(t, beta, "T-1"); st != backlog.Blocked {
		t.Fatalf("after the failed run: %v", st)
	}
	rec := do(t, h, "POST", "/api/runs/"+beta.ID+"/T-1/retry", "{}")
	if rec.Code != http.StatusOK {
		t.Fatalf("retry: %d %s", rec.Code, rec.Body)
	}
	var got struct{ Run runJSON }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Run.ID == "" || got.Run.ItemID != "T-1" {
		t.Fatalf("retry answer: %s", rec.Body)
	}
	d.Wait()
	if st := itemStatus(t, beta, "T-1"); st != backlog.InReview {
		t.Fatalf("after the retry: %v", st)
	}
	if rec := do(t, h, "POST", "/api/runs/"+beta.ID+"/T-1/retry", "{}"); rec.Code != http.StatusConflict {
		t.Fatalf("retry of an In review item: %d %s", rec.Code, rec.Body)
	}
	if n := countKind(t, s, "run"); n != 1 {
		t.Fatalf("%d audit events of kind run, want 1", n)
	}
	if rec := do(t, h, "POST", "/api/runs/nope/T-1/retry", "{}"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown project: %d", rec.Code)
	}
}

func TestRunJSONCarriesRetryLinks(t *testing.T) {
	s, _ := newServer(t)
	now := fixedNow(s, time.Now())
	beta := gitProject(t, s)
	for _, r := range []struct{ id, state, reason, retryOf string }{
		{"r-1", dispatch.StateFailed, "timeout after 30 min (retried automatically)", ""},
		{"r-2", dispatch.StateReview, "", "r-1"},
	} {
		if _, err := s.DB.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, state, reason, started, retry_of)
			VALUES (?, ?, 'T-1', 'claude', 'm', 's', 'baton/T-1', 'main', '/x', ?, ?, ?, ?)`, r.id, beta.ID, r.state, r.reason, now.Unix(), r.retryOf); err != nil {
			t.Fatal(err)
		}
	}
	runs := list(t, getJSON(t, s.Handler(), "/api/runs")["runs"])
	by := map[string]map[string]any{}
	for _, v := range runs {
		by[obj(v)["id"].(string)] = obj(v)
	}
	if by["r-1"]["retried_as"] != "r-2" || by["r-1"]["retry_of"] != nil {
		t.Fatalf("r-1 = %v", by["r-1"])
	}
	if by["r-2"]["retry_of"] != "r-1" || by["r-2"]["retried_as"] != nil {
		t.Fatalf("r-2 = %v", by["r-2"])
	}
}

func TestRetryMacQueuesMoveThenRun(t *testing.T) {
	e := newMacEnv(t)
	h := e.s.Handler()
	if rec := send(t, h, "POST", "/api/runs/"+e.pid+"/T-1/retry", `{}`, nil); rec.Code != http.StatusConflict {
		t.Fatalf("retry of a Ready Mac item: %d %s", rec.Code, rec.Body)
	}
	b, _ := json.Marshal(satellite.ItemPayload{ProjectID: "shop-1", ID: "T-3", Title: "Flaky", Status: "Blocked", Owner: "agent", Size: "s"})
	storeSat(t, e.s.DB, e.device, satellite.BatchItem{Kind: satellite.KindItem, Payload: b}, e.now)
	rec := send(t, h, "POST", "/api/runs/"+e.pid+"/T-3/retry", `{}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("mac retry: %d %s", rec.Code, rec.Body)
	}
	rows, err := e.s.DB.Query(`SELECT kind, payload FROM sat_commands WHERE device = ? ORDER BY id`, e.device)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var kinds []string
	var movePayload string
	for rows.Next() {
		var k, p string
		if err := rows.Scan(&k, &p); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, k)
		if k == satellite.CmdMove {
			movePayload = p
		}
	}
	if strings.Join(kinds, ",") != "move,run" || !strings.Contains(movePayload, `"to":"Ready"`) || !strings.Contains(movePayload, `"note":"Blocked:"`) {
		t.Fatalf("commands = %v, move = %s", kinds, movePayload)
	}
	e.s.Identity = func(*http.Request) (string, bool) { return "", false }
	if rec := send(t, h, "POST", "/api/runs/"+e.pid+"/T-3/retry", `{}`, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("no identity: %d", rec.Code)
	}
}
