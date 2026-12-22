package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"baton/internal/config"
)

// TestIngestReadsAgentHome: in the server role agents run as baton-agent,
// each run with its own HOME; the runner moves the session logs to
// server.agent_home/logs/<run>, and costs and the budget must see them (for
// runs Baton knows). The shared agent home's own logs are not read any more,
// and the local role reads only its own HOME.
func TestIngestReadsAgentHome(t *testing.T) {
	for _, role := range []string{config.RoleServer, config.RoleLocal} {
		t.Run(role, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("HOME", filepath.Join(root, "home"))
			agentHome := filepath.Join(root, "agent")
			line := `{"type":"assistant","sessionId":"s-agent-1","cwd":"/srv/agent/work/r-1-aaaaaa","timestamp":"2026-12-10T10:02:00.000Z","uuid":"u-1","message":{"id":"msg_AGENT","model":"claude-sonnet-5-5","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}` + "\n"
			for _, p := range []string{
				filepath.Join(agentHome, "logs", "r-1-aaaaaa", "claude", "-srv-agent-work-r-1-aaaaaa-repo", "s-agent-1.jsonl"),
				filepath.Join(agentHome, ".claude", "projects", "-old", "s-shared.jsonl"),
			} {
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				body := line
				if filepath.Base(p) == "s-shared.jsonl" {
					body = strings.ReplaceAll(line, "s-agent-1", "s-shared")
				}
				if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cfg := config.Default()
			cfg.Role = role
			cfg.DataDir = filepath.Join(root, "data")
			cfg.Server.AgentHome = agentHome
			e := openTestEnv(t, cfg)
			if _, err := e.db.Exec(`INSERT INTO runs (id, project_id, item_id, tool, model, size, branch, base_branch, worktree, session, state, started)
				VALUES ('r-1-aaaaaa', 'p', 'T-1', 'claude', 'm', 's', 'baton/x', 'main', '/w', 's-agent-1', 'review', 1)`); err != nil {
				t.Fatal(err)
			}
			if _, err := ingest(context.Background(), e); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := e.db.QueryRow(`SELECT count(*) FROM usage WHERE session = 's-agent-1'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if want := map[string]int{config.RoleServer: 1, config.RoleLocal: 0}[role]; n != want {
				t.Fatalf("agent usage rows = %d, want %d", n, want)
			}
			if err := e.db.QueryRow(`SELECT count(*) FROM usage WHERE session = 's-shared'`).Scan(&n); err != nil || n != 0 {
				t.Fatalf("the shared agent home's logs were read: %d %v", n, err)
			}
		})
	}
}
