package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"baton/internal/auth"
	"baton/internal/backlog"
	"baton/internal/dispatch"
	"baton/internal/satellite"
)

// e2ePlanClaude answers a plan routine: one task in a json block (\u0060 is a backquote).
const e2ePlanClaude = `#!/bin/sh
cat <<'EOF'
{"result":"Plan.\n\u0060\u0060\u0060json\n{\"tasks\":[{\"title\":\"Add the planned thing\",\"body\":\"Where: main.go\",\"size\":\"s\"}]}\n\u0060\u0060\u0060","is_error":false,"total_cost_usd":0.2}
EOF
`

// TestE2ERoutines is the server role end to end: a routine is created only from a passkey session,
// its run goes through the runner as baton-agent (nothing is imported, merged or pushed), the report
// is kept in Baton and a Telegram message with the link goes out; a plan routine files a held,
// #routine-tagged task through the backlog path.
func TestE2ERoutines(t *testing.T) {
	x := newE2EWith(t, true)
	x.moveHome()
	// The project's agents are on hold, as after every home move: routine runs are read-only and go
	// anyway; the tasks a plan files stay under the hold like any task.
	if err := satellite.SetDispatchHold(x.srvEnv.db, x.srvGamma.ID, true); err != nil {
		t.Fatal(err)
	}
	pk, err := x.srv.auth.NewSessionVia("e2e browser", auth.MethodPasskey)
	if err != nil {
		t.Fatal(err)
	}
	totp, err := x.srv.auth.NewSessionVia("e2e browser", auth.MethodTOTP)
	if err != nil {
		t.Fatal(err)
	}
	as := func(cookie, method, path, body string) (int, string) {
		x.cookie = cookie
		return x.browser(method, path, body)
	}
	report := `{"name":"Weekly research","kind":"report","project_id":"` + x.srvGamma.ID + `","schedule":{"kind":"weekly","weekday":6,"time":"10:00"},"size":"s","instructions":"Research."}`
	if code, body := as(totp, "POST", "/api/routines", report); code != http.StatusForbidden || !strings.Contains(body, "passkey") {
		t.Fatalf("TOTP session created a routine: %d %s", code, body)
	}
	code, body := as(pk, "POST", "/api/routines", report)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var rt struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal([]byte(body), &rt)
	id := strconv.FormatInt(rt.ID, 10)
	beforeBacklog, _ := os.ReadFile(filepath.Join(x.srvGamma.Path, "BACKLOG.md"))
	branches := gitIn(t, x.srvGamma.Path, "branch", "--list")

	// Run now needs only the owner's identity.
	if code, body := as(totp, "POST", "/api/routines/"+id+"/run", "{}"); code != http.StatusAccepted {
		t.Fatalf("run now: %d %s", code, body)
	}
	x.srv.routines.Wait()
	code, body = as(totp, "GET", "/api/routines/"+id+"/runs", "")
	var runs struct {
		Runs []struct {
			State  string  `json:"state"`
			Result string  `json:"result"`
			RunID  string  `json:"run_id"`
			USD    float64 `json:"usd"`
		} `json:"runs"`
	}
	if err := json.Unmarshal([]byte(body), &runs); err != nil || code != 200 || len(runs.Runs) != 1 {
		t.Fatalf("runs: %d %s", code, body)
	}
	got := runs.Runs[0]
	if got.State != "done" || got.Result != "Added the remote thing." || got.USD != 0.61 || got.RunID == "" {
		t.Fatalf("run = %+v", got)
	}
	run, err := dispatch.ListRuns(x.srvEnv.db, dispatch.StateDone)
	if err != nil || len(run) != 1 || run[0].ItemID != "R-"+id || !dispatch.AgentPath(x.srvEnv.cfg, run[0].Worktree) {
		t.Fatalf("task runs = %+v, %v", run, err)
	}
	// The agent committed a file; none of it reached Baton's repo, the backlog or the bundle store.
	if after, _ := os.ReadFile(filepath.Join(x.srvGamma.Path, "BACKLOG.md")); string(after) != string(beforeBacklog) {
		t.Errorf("BACKLOG.md changed:\n%s", after)
	}
	if now := gitIn(t, x.srvGamma.Path, "branch", "--list"); now != branches {
		t.Errorf("branches %q -> %q", branches, now)
	}
	if _, err := os.Stat(filepath.Join(x.agentHome, "out", run[0].ID+".bundle")); err == nil {
		t.Error("the unimported bundle was not released")
	}
	if _, err := os.Stat(run[0].Worktree); err == nil {
		t.Error("the runner left its clone")
	}
	if msgs := x.sent.all(); !hasMsg(msgs, "Routine: Weekly research (gamma)") || !hasMsg(msgs, "https://"+e2eHost+"/#/routines") {
		t.Errorf("messages = %q", msgs)
	}

	// A plan routine through the same runner: the fake agent proposes one task.
	if err := os.WriteFile(filepath.Join(x.root, "bin", "claude"), []byte(e2ePlanClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	plan := `{"name":"Planner","kind":"plan","project_id":"` + x.srvGamma.ID + `","schedule":{"kind":"hourly","time":"06:15","to":"23:15"},"size":"s","ready_target":3,"max_new":2}`
	code, body = as(pk, "POST", "/api/routines", plan)
	if code != http.StatusCreated {
		t.Fatalf("create plan: %d %s", code, body)
	}
	var pl struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal([]byte(body), &pl)
	if code, body := as(pk, "POST", "/api/routines/"+strconv.FormatInt(pl.ID, 10)+"/run", "{}"); code != http.StatusAccepted {
		t.Fatalf("run plan: %d %s", code, body)
	}
	x.srv.routines.Wait()
	it := itemIn(t, x.srvGamma, "Add the planned thing")
	tagged := strings.Join(it.Tags, " ")
	if it.Status != backlog.Ready || it.Owner != "agent" || !strings.Contains(tagged, "routine") || !strings.Contains(tagged, "held") {
		t.Fatalf("planned item = %+v", it)
	}
	// The dispatcher never starts a held task on its own.
	if started, err := x.srv.d.Tick(x.ctx); err != nil || len(started) != 0 {
		t.Errorf("the dispatcher started %v (%v)", started, err)
	}

	// An autostarting plan files a task without #held; the project's Hold still keeps the dispatcher off it.
	auto := strings.Replace(e2ePlanClaude, "Add the planned thing", "Add the autostarted thing", 1)
	if err := os.WriteFile(filepath.Join(x.root, "bin", "claude"), []byte(auto), 0o755); err != nil {
		t.Fatal(err)
	}
	autoPlan := strings.Replace(plan, `"name":"Planner"`, `"name":"Autostart planner","autostart":true`, 1)
	code, body = as(pk, "POST", "/api/routines", autoPlan)
	if code != http.StatusCreated {
		t.Fatalf("create autostart plan: %d %s", code, body)
	}
	var ap struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal([]byte(body), &ap)
	if code, body := as(pk, "POST", "/api/routines/"+strconv.FormatInt(ap.ID, 10)+"/run", "{}"); code != http.StatusAccepted {
		t.Fatalf("run autostart plan: %d %s", code, body)
	}
	x.srv.routines.Wait()
	au := itemIn(t, x.srvGamma, "Add the autostarted thing")
	if strings.Contains(strings.Join(au.Tags, " "), "held") || !strings.Contains(strings.Join(au.Tags, " "), "routine") {
		t.Fatalf("autostarted item = %+v", au)
	}
	if started, err := x.srv.d.Tick(x.ctx); err != nil || len(started) != 0 {
		t.Errorf("the dispatcher started %v although the project's agents are on hold (%v)", started, err)
	}
}

func hasMsg(msgs []string, sub string) bool {
	for _, m := range msgs {
		if strings.Contains(m, sub) {
			return true
		}
	}
	return false
}
