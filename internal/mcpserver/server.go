// Package mcpserver exposes baton's backlog, quality gate, cost report and
// project facts to Claude Code and Codex as an MCP server. Agents can add and
// move tasks and propose decisions; no tool answers a decision.
package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/state"
	"baton/internal/usage"
)

// Options configure the server.
type Options struct {
	DB     *state.DB
	Config config.Config
	// Cwd is the server's working directory; it picks the default project
	// (both agents start MCP servers in the session's directory).
	Cwd     string
	Version string
	// Logger receives tool calls and SDK activity. Never stdout: stdout is the protocol.
	Logger *slog.Logger
	// Prices loads the price table for cost_summary (default: config.PricesPath()).
	Prices func() (usage.Prices, error)
	// OnMissing is called for each tool a gate check reported missing.
	OnMissing func(db *state.DB, p projects.Project, tool string)
	Now       func() time.Time
	// Remote, set in the satellite role, receives the backlog tools of
	// server-homed projects instead of the local BACKLOG.md.
	Remote RemoteBacklog
}

// instructions are sent to clients on initialize.
const instructions = `Baton keeps the backlog (BACKLOG.md), quality gate and cost report for the owner's projects.
At session start call backlog_list (and project_info for type, brain note and gate status).
Add work with backlog_add and move it with backlog_update; Done needs an Evidence note, Blocked a Blocked note.
Questions for the owner go through decision_propose; agents never answer, close or move decisions.
Run check_run (full: true before Done) to verify. "project" defaults to the project containing the working directory.`

type server struct {
	o   Options
	log *slog.Logger
}

// New returns an MCP server with baton's seven tools registered.
func New(o Options) *mcp.Server {
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.Prices == nil {
		o.Prices = func() (usage.Prices, error) { return usage.LoadPrices(config.PricesPath()) }
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Version == "" {
		o.Version = "dev"
	}
	s := &server{o: o, log: o.Logger}
	srv := mcp.NewServer(&mcp.Implementation{Name: "baton", Title: "Baton", Version: o.Version},
		&mcp.ServerOptions{Instructions: instructions, Logger: o.Logger})
	s.register(srv)
	return srv
}

// RunStdio serves one session on stdin/stdout until the client disconnects
// or ctx is cancelled.
func RunStdio(ctx context.Context, o Options) error {
	err := New(o).Run(ctx, &mcp.StdioTransport{})
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// handler is a tool body: the structured result, a short text summary for
// the agent, or an error that becomes a tool error (IsError) with its text.
type handler[In, Out any] func(ctx context.Context, in In) (Out, string, error)

func addTool[In, Out any](s *server, srv *mcp.Server, t *mcp.Tool, h handler[In, Out]) {
	mcp.AddTool(srv, t, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		start := time.Now()
		out, summary, err := h(ctx, in)
		if err != nil {
			s.log.Warn("tool error", "tool", t.Name, "args", in, "error", err.Error(), "ms", time.Since(start).Milliseconds())
			var zero Out
			return nil, zero, err
		}
		s.log.Info("tool call", "tool", t.Name, "args", in, "ms", time.Since(start).Milliseconds())
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: summary}}}, out, nil
	})
}

func ptr[T any](v T) *T { return &v }

func readOnly(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, OpenWorldHint: ptr(false)}
}

func writes(title string, idempotent bool) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{Title: title, DestructiveHint: ptr(false), IdempotentHint: idempotent, OpenWorldHint: ptr(false)}
}

func (s *server) register(srv *mcp.Server) {
	addTool(s, srv, &mcp.Tool{
		Name: "backlog_list",
		Description: "List the project's backlog items (BACKLOG.md) with status, owner, size, priority, tags and notes; " +
			"by default everything except Done.",
		Annotations: readOnly("List backlog"),
	}, remoted(s, "list", s.backlogList))
	addTool(s, srv, &mcp.Tool{
		Name: "backlog_add",
		Description: "Add a task (next T- id) to the project's backlog in Ready; use it before any non-trivial work, " +
			"and use decision_propose instead for anything the owner must decide.",
		Annotations: writes("Add backlog task", false),
	}, remoted(s, "add", s.backlogAdd))
	addTool(s, srv, &mcp.Tool{
		Name: "backlog_update",
		Description: "Move a task to another status and/or set one note on it (Evidence is required for done, " +
			"Blocked for blocked); decisions (D- items) cannot be moved or answered by agents.",
		Annotations: writes("Update backlog task", true),
	}, remoted(s, "update", s.backlogUpdate))
	addTool(s, srv, &mcp.Tool{
		Name: "decision_propose",
		Description: "Propose a decision for the owner as a D- item in Needs decision with context, lettered options and " +
			"your recommendation, then carry on with other work; the owner answers it, never an agent.",
		Annotations: writes("Propose decision", false),
	}, remoted(s, "propose", s.decisionPropose))
	addTool(s, srv, &mcp.Tool{
		Name: "check_run",
		Description: "Run the project's quality gate (gitleaks, TLS check, linters, tests) on staged files, or on the whole " +
			"project with full: true (required before moving an item to Done), and report each check.",
		Annotations: writes("Run quality gate", true),
	}, s.checkRun)
	addTool(s, srv, &mcp.Tool{
		Name: "cost_summary",
		Description: "Summarise Claude Code and Codex token usage as API-equivalent USD over the last since_days days, " +
			"grouped by project, model, tool or day.",
		Annotations: readOnly("Cost summary"),
	}, s.costSummary)
	addTool(s, srv, &mcp.Tool{
		Name: "project_info",
		Description: "Describe a project: root, profile, detected types, linked brain note, gate policy and last gate run, " +
			"hook status and backlog counts including open decisions.",
		Annotations: readOnly("Project info"),
	}, s.projectInfo)
}

// project resolves the project argument (name, id or path), defaulting to the
// project containing the server's working directory.
func (s *server) project(arg string) (projects.Project, error) {
	if arg != "" {
		p, err := projects.Get(s.o.DB, arg)
		switch {
		case errors.Is(err, projects.ErrNotFound):
			return p, fmt.Errorf("unknown project %q: pass a project name or id as listed by `baton projects`, or run `baton scan` if the repo is new", arg)
		case errors.Is(err, projects.ErrAmbiguous):
			return p, fmt.Errorf("project name %q exists in several roots: pass the project id instead (see `baton projects`)", arg)
		case err != nil:
			return p, fmt.Errorf("project %q: %w", arg, err)
		}
		return p, nil
	}
	if p, ok := projects.ForPath(s.o.DB, s.o.Cwd); ok {
		return p, nil
	}
	return projects.Project{}, fmt.Errorf("no baton project contains the server's working directory %s: pass the project argument "+
		"(name or id, see `baton projects`), or ask the owner to run `baton scan` (and `baton init` in the repo) to register it", s.o.Cwd)
}

// writable resolves the project and refuses any that is not tracked: baton
// writes nothing to a project until the owner tracks it.
func (s *server) writable(arg string) (projects.Project, error) {
	p, err := s.project(arg)
	if err != nil {
		return p, err
	}
	if s.inWorktree() {
		return p, fmt.Errorf("this session runs in a baton worktree: the dispatcher owns BACKLOG.md, so backlog writes are refused; put open points in your final summary instead")
	}
	switch p.Track {
	case projects.TrackTracked:
		return p, nil
	case projects.TrackIgnored:
		return p, fmt.Errorf("project %s is ignored by baton, so its backlog is read-only; the owner can enable it with `baton track %s`", p.Name, p.Name)
	}
	return p, fmt.Errorf("project %s is not tracked by baton yet, so its backlog is read-only; the owner can enable it with `baton track %s`", p.Name, p.Name)
}

func trackWord(t int) string {
	switch t {
	case projects.TrackTracked:
		return "tracked"
	case projects.TrackIgnored:
		return "ignored"
	default:
		return "new"
	}
}

// inWorktree reports whether the server runs inside a dispatcher worktree.
func (s *server) inWorktree() bool {
	if s.o.Cwd == "" || s.o.Config.DataDir == "" {
		return false
	}
	root := filepath.Join(s.o.Config.DataDir, "worktrees") + string(filepath.Separator)
	cwd := filepath.Clean(s.o.Cwd) + string(filepath.Separator)
	return strings.HasPrefix(cwd, root)
}
