package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"baton/internal/projects"
)

// RemoteBacklog forwards backlog calls of server-homed projects to the
// server (satellite role). The server is the single writer of their
// BACKLOG.md; the Mac's copy updates on git pull.
type RemoteBacklog interface {
	// Homed reports whether p's backlog lives on the server.
	Homed(p projects.Project) bool
	// Backlog runs op (list, add, update, propose) on the server with the
	// tool's arguments and returns its structured result and summary.
	Backlog(ctx context.Context, p projects.Project, op string, args any) (result json.RawMessage, summary string, err error)
}

// projectArg is implemented by the arguments of the proxied tools.
type projectArg interface{ projectArg() string }

func (a listArgs) projectArg() string    { return a.Project }
func (a addArgs) projectArg() string     { return a.Project }
func (a updateArgs) projectArg() string  { return a.Project }
func (a proposeArgs) projectArg() string { return a.Project }

// remoted sends a backlog tool to Options.Remote when the project is homed
// on the server. Nothing is written locally then: an unreachable server is
// an error ("server unreachable, try again").
func remoted[In projectArg, Out any](s *server, op string, h handler[In, Out]) handler[In, Out] {
	return func(ctx context.Context, in In) (Out, string, error) {
		var zero Out
		if s.o.Remote == nil {
			return h(ctx, in)
		}
		p, err := s.project(in.projectArg())
		if err != nil || !s.o.Remote.Homed(p) {
			return h(ctx, in)
		}
		if op != "list" {
			if _, err := s.writable(in.projectArg()); err != nil {
				return zero, "", err
			}
		}
		raw, summary, err := s.o.Remote.Backlog(ctx, p, op, in)
		if err != nil {
			return zero, "", fmt.Errorf("%s is homed on the server: %w", p.Name, err)
		}
		var out Out
		if err := json.Unmarshal(raw, &out); err != nil {
			return zero, "", fmt.Errorf("%s: unreadable answer from the server: %w", p.Name, err)
		}
		return out, summary, nil
	}
}

// HandleBacklog runs one backlog tool (list, add, update, propose) for the
// satellite proxy on the server, with the same validation and writes as the
// MCP tool, on the project with id projectID (the request's own project
// field is ignored). Unknown fields are refused.
func HandleBacklog(ctx context.Context, o Options, op, projectID string, args json.RawMessage) (json.RawMessage, string, error) {
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	o.Cwd = "" // the project comes from projectID, never from a directory
	s := &server{o: o, log: o.Logger}
	switch op {
	case "list":
		return runRemote(ctx, args, projectID, s.backlogList)
	case "add":
		return runRemote(ctx, args, projectID, s.backlogAdd)
	case "update":
		return runRemote(ctx, args, projectID, s.backlogUpdate)
	case "propose":
		return runRemote(ctx, args, projectID, s.decisionPropose)
	}
	return nil, "", fmt.Errorf("backlog op %q: want list, add, update or propose", op)
}

// settable lets runRemote overwrite the project argument.
type settable[In any] interface {
	*In
	setProject(string)
}

func (a *listArgs) setProject(p string)    { a.Project = p }
func (a *addArgs) setProject(p string)     { a.Project = p }
func (a *updateArgs) setProject(p string)  { a.Project = p }
func (a *proposeArgs) setProject(p string) { a.Project = p }

func runRemote[In any, PIn settable[In], Out any](ctx context.Context, args json.RawMessage, projectID string, h handler[In, Out]) (json.RawMessage, string, error) {
	var in In
	if len(bytes.TrimSpace(args)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(args))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			return nil, "", fmt.Errorf("arguments: %w", err)
		}
	}
	PIn(&in).setProject(projectID)
	out, summary, err := h(ctx, in)
	if err != nil {
		return nil, "", err
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, "", errors.New("result not encodable")
	}
	return raw, summary, nil
}
