package main

import (
	"io"
	"log/slog"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"baton/internal/backlog"
	"baton/internal/dispatch"
)

// A review on the run branch's pull request sends the item back (T-77), through the server's real wiring.
func TestE2EPullReviewSendsItemBack(t *testing.T) {
	x := newE2E(t)
	x.srv.syncer.Cfg.Server.ForgejoPulls = true
	x.srv.syncer.Cfg.Server.ForgejoReviewers = []string{"owner"}
	x.moveHome()
	opened, tip := "", ""
	x.forgejo.pulls = func(w http.ResponseWriter, r *http.Request) {
		first := r.URL.Query().Get("page") == "1"
		switch {
		case r.URL.Path == "/api/v1/user":
			_, _ = io.WriteString(w, `{"login":"baton"}`)
		case r.Method == http.MethodPost:
			opened = r.URL.Path
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"number":1}`)
		case strings.HasSuffix(r.URL.Path, "/reviews") && first:
			_, _ = io.WriteString(w, `[{"id":1,"state":"REQUEST_CHANGES","body":"add a test","user":{"login":"owner"},"commit_id":"`+tip+`"}]`)
		default:
			_, _ = io.WriteString(w, `[]`)
		}
	}
	if code, body := x.browser("POST", "/api/items", `{"project":"`+x.srvGamma.ID+`","title":"Reviewed there","size":"s"}`); code != 200 {
		t.Fatalf("add: %d %s", code, body)
	}
	it := itemIn(t, x.srvGamma, "Reviewed there")
	if code, body := x.browser("POST", "/api/runs/"+x.srvGamma.ID+"/"+it.ID, "{}"); code != 200 {
		t.Fatalf("run: %d %s", code, body)
	}
	x.srv.d.Wait()
	ran, err := dispatch.GetRun(x.srvEnv.db, x.srvGamma.ID, it.ID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("git", "-C", x.srvGamma.Path, "rev-parse", ran.Branch).Output()
	if err != nil {
		t.Fatal(err)
	}
	tip = strings.TrimSpace(string(out))
	if err := syncRound(x.ctx, x.srvEnv, x.srv.syncer, map[string]error{}, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	if opened != "/api/v1/repos/baton/gamma/pulls" {
		t.Fatalf("pull opened at %q", opened)
	}
	run, err := dispatch.GetRun(x.srvEnv.db, x.srvGamma.ID, it.ID)
	if err != nil || run.State != dispatch.StateSentBack {
		t.Fatalf("run = %+v %v", run, err)
	}
	got := itemIn(t, x.srvGamma, "Reviewed there")
	note := ""
	for _, n := range got.Notes {
		if n.Key == backlog.KeyFeedback {
			note = n.Text
		}
	}
	if got.Status != backlog.Ready || note != "Review of pull request #1: owner: add a test" {
		t.Fatalf("item = %v %q", got.Status, note)
	}
	// the autopilot is wired to the same pull request
	why, err := x.srv.autopilot.Objection(x.ctx, run)
	if err != nil || why != "owner asks for changes on pull request #1" {
		t.Fatalf("objection = %q %v", why, err)
	}
}

// A Forgejo that hangs costs a sync round at most the pull step's budget.
func TestE2EPullStepIsBounded(t *testing.T) {
	old := pullsRoundBudget
	pullsRoundBudget = 300 * time.Millisecond
	t.Cleanup(func() { pullsRoundBudget = old })
	x := newE2E(t)
	x.srv.syncer.Cfg.Server.ForgejoPulls = true
	x.moveHome()
	x.forgejo.pulls = func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // so that the server notices the client giving up
		select {
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
	}
	if code, body := x.browser("POST", "/api/items", `{"project":"`+x.srvGamma.ID+`","title":"Hangs there","size":"s"}`); code != 200 {
		t.Fatalf("add: %d %s", code, body)
	}
	it := itemIn(t, x.srvGamma, "Hangs there")
	if code, body := x.browser("POST", "/api/runs/"+x.srvGamma.ID+"/"+it.ID, "{}"); code != 200 {
		t.Fatalf("run: %d %s", code, body)
	}
	x.srv.d.Wait()
	start := time.Now()
	if err := syncRound(x.ctx, x.srvEnv, x.srv.syncer, map[string]error{}, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("the round took %s", took)
	}
}
