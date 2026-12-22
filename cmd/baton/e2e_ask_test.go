package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"baton/internal/dispatch"
	"baton/internal/orchestrator"
	"baton/internal/projects"
)

// askAgent is a scripted model: it records prompts and answers in order.
type askAgent struct {
	mu      sync.Mutex
	replies []string
	prompts []string
}

func (a *askAgent) run(_ context.Context, _, prompt string, _ float64) (orchestrator.AgentResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.prompts = append(a.prompts, prompt)
	r := a.replies[0]
	a.replies = a.replies[1:]
	return orchestrator.AgentResult{Text: r, USD: 0.02}, nil
}

func decodeAsk(t *testing.T, body string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
}

// TestAskEndToEnd: the owner's browser session talks to the one chat on the
// server: a message becomes a proposal, a click files the tasks into a
// server-homed project (and starts the first), and a new project is made on
// Forgejo, cloned, registered and given its first commit. A device token
// reaches none of it.
func TestAskEndToEnd(t *testing.T) {
	x := newE2E(t)
	x.moveHome() // gamma is now a server-homed project
	ag := &askAgent{}
	x.srv.web.Ask.Agent = ag.run
	gamma := x.srvGamma

	// A message becomes a proposal; nothing is filed by sending it.
	ag.replies = []string{`{"reply":"Two steps in gamma.","project_id":"` + gamma.ID + `","new_project":null,"tasks":[` +
		`{"title":"Add the thing","size":"s","body":"ship it"},{"title":"Test the thing","size":"s","body":"","after_previous":true}],"start":true,"confidence":0.9,"alternatives":[]}`}
	before, _ := os.ReadFile(filepath.Join(gamma.Path, "BACKLOG.md"))
	code, body := x.browser("POST", "/api/ask/messages", `{"text":"gamma: add the thing and test it"}`)
	if code != 200 {
		t.Fatalf("send: %d %s", code, body)
	}
	var sent struct {
		Assistant struct {
			ID       int64  `json:"id"`
			State    string `json:"state"`
			Proposal struct {
				ProjectID string `json:"project_id"`
				Fixed     bool   `json:"fixed"`
			} `json:"proposal"`
		} `json:"assistant"`
	}
	decodeAsk(t, body, &sent)
	if sent.Assistant.State != "proposed" || sent.Assistant.Proposal.ProjectID != gamma.ID || !sent.Assistant.Proposal.Fixed {
		t.Fatalf("proposal: %s", body)
	}
	if after, _ := os.ReadFile(filepath.Join(gamma.Path, "BACKLOG.md")); string(after) != string(before) {
		t.Fatal("sending a message changed the backlog")
	}
	if strings.Contains(ag.prompts[0], "yonder-") || strings.Contains(ag.prompts[0], "shop") {
		t.Fatalf("the prompt mentions the Yonder project:\n%s", ag.prompts[0])
	}

	// File and run: the tasks are in BACKLOG.md and the first one runs.
	code, body = x.browser("POST", "/api/ask/messages/"+itoa(sent.Assistant.ID)+"/apply", `{"action":"file_run"}`)
	if code != 200 {
		t.Fatalf("apply: %d %s", code, body)
	}
	var applied struct {
		Message struct {
			State  string `json:"state"`
			Result struct {
				RunID string `json:"run_id"`
				Items []struct {
					ID string `json:"id"`
				} `json:"items"`
			} `json:"result"`
		} `json:"message"`
	}
	decodeAsk(t, body, &applied)
	if applied.Message.State != "started" || applied.Message.Result.RunID == "" || len(applied.Message.Result.Items) != 2 {
		t.Fatalf("applied: %s", body)
	}
	x.srv.d.Wait()
	first := itemIn(t, gamma, "Add the thing")
	second := itemIn(t, gamma, "Test the thing")
	if first.Owner != "agent" || first.Size != "s" || len(second.Dependencies()) != 1 {
		t.Fatalf("filed items: %+v %+v", first, second)
	}
	if runs, _ := dispatch.ListRuns(x.srvEnv.db); len(runs) != 1 || runs[0].ItemID != first.ID {
		t.Fatalf("runs = %+v", runs)
	}
	if code, _ := x.browser("POST", "/api/ask/messages/"+itoa(sent.Assistant.ID)+"/apply", `{"action":"file"}`); code != http.StatusConflict {
		t.Fatalf("second apply: %d", code)
	}

	// A new project: repo, clone, first commit, push, registration.
	ag.replies = []string{`{"reply":"New project.","project_id":null,"new_project":{"name":"garage-door","summary":"Open the garage door.","brain_folder":""},` +
		`"tasks":[{"title":"Wire the relay","size":"m","body":"GPIO 4"}],"start":false,"confidence":0.7,"alternatives":[]}`}
	code, body = x.browser("POST", "/api/ask/messages", `{"text":"I want a garage door opener"}`)
	if code != 200 {
		t.Fatalf("send: %d %s", code, body)
	}
	decodeAsk(t, body, &sent)
	code, body = x.browser("POST", "/api/ask/messages/"+itoa(sent.Assistant.ID)+"/apply", `{"action":"create"}`)
	if code != 200 {
		t.Fatalf("create: %d %s", code, body)
	}
	np, err := projects.Get(x.srvEnv.db, "garage-door")
	if err != nil || np.Track != projects.TrackTracked || np.Profile != "private" {
		t.Fatalf("new project = %+v %v", np, err)
	}
	bare := filepath.Join(x.forgejo.root, "baton", "garage-door.git")
	if got := gitIn(t, bare, "ls-tree", "-r", "--name-only", "main"); !strings.Contains(got, "BACKLOG.md") || !strings.Contains(got, "AGENTS.md") {
		t.Fatalf("first commit files: %s", got)
	}
	if got := gitIn(t, bare, "log", "-1", "--format=%an <%ae>", "main"); got != "Test <test@example.invalid>" {
		t.Fatalf("first commit author = %q", got)
	}
	if it := itemIn(t, np, "Wire the relay"); it.Status.Title() != "Ready" {
		t.Fatalf("new project's task = %+v", it)
	}

	// The thread survives and clears.
	code, body = x.browser("GET", "/api/ask", "")
	if code != 200 || !strings.Contains(body, "Wire the relay") || !strings.Contains(body, `"can_create":true`) {
		t.Fatalf("thread: %d %s", code, body)
	}
	if code, _ := x.browser("POST", "/api/ask/clear", "{}"); code != 200 {
		t.Fatal("clear failed")
	}
	if code, body = x.browser("GET", "/api/ask", ""); code != 200 || strings.Contains(body, "Wire the relay") {
		t.Fatalf("after clear: %d %s", code, body)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
