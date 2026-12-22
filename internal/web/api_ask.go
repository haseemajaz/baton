package web

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/orchestrator"
	"baton/internal/projects"
)

// Ask is the server role's one chat. Its routes exist only when Server.Ask is
// set (server role); like the manual run, they are browser routes: the auth
// middleware refuses device tokens, and every handler also needs the owner's
// verified identity (fail closed), because a proposal can file, start and
// create work.
//
//	GET  /api/ask                          the thread, the projects for the picker, the spending
//	POST /api/ask/messages                 {text, project?, model?} -> the message and its proposal
//	POST /api/ask/messages/{id}/apply      {action, project_id?, titles?, name?} -> the updated message
//	                                       (action investigate starts the card's read-only run, T-67)
//	POST /api/ask/clear                    start a new thread
//	GET  /api/ask/threads?q=               past conversations, searched by text
//	POST /api/ask/threads/{thread}/open    go on with a past conversation
func (s *Server) registerAsk(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/ask", s.askGet)
	mux.HandleFunc("POST /api/ask/messages", s.askSend)
	mux.HandleFunc("POST /api/ask/messages/{id}/apply", s.askApply)
	mux.HandleFunc("POST /api/ask/clear", s.askClear)
	mux.HandleFunc("GET /api/ask/threads", s.askThreads)
	mux.HandleFunc("POST /api/ask/threads/{thread}/open", s.askOpen)
}

// askWho returns the owner's identity for an Ask request, or writes the refusal.
func (s *Server) askWho(w http.ResponseWriter, r *http.Request) (string, bool) {
	if s.Cfg.Role != config.RoleServer || s.Ask == nil {
		writeErr(w, http.StatusNotFound, errors.New("unknown API route"))
		return "", false
	}
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return "", false
	}
	return who, true
}

type askMessageJSON struct {
	orchestrator.Message
	// Created is the RFC 3339 time (the embedded field marshals the same way;
	// this keeps the contract explicit).
	Created string `json:"created"`
}

func toAskMessage(m orchestrator.Message) askMessageJSON {
	return askMessageJSON{Message: m, Created: rfcOr(m.Created)}
}

func askMessages(ms []orchestrator.Message) []askMessageJSON {
	out := make([]askMessageJSON, 0, len(ms))
	for _, m := range ms {
		out = append(out, toAskMessage(m))
	}
	return out
}

func (s *Server) askGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.askWho(w, r); !ok {
		return
	}
	thread := s.Ask.Thread()
	msgs, err := s.Ask.Messages(thread, 100)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	cat, err := s.Ask.Catalogue()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	spent, err := s.Ask.SpentToday()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	oc := s.Cfg.Orchestrator
	writeJSON(w, map[string]any{
		"thread": thread, "messages": askMessages(msgs), "projects": cat.Options(),
		"can_create": s.Ask.Projects != nil, "can_run": s.Ask.Run != nil,
		"can_investigate": s.Ask.Investigate != nil, "investigate_usd": oc.InvestigateUSD,
		"investigations_running": nonNil(s.Ask.RunningInvestigations()),
		"spent_usd":              spent, "daily_usd": oc.DailyUSD, "per_message_usd": oc.PerMessageUSD, "model": oc.Model, "models": orchestrator.Models,
	})
}

func (s *Server) askSend(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.askWho(w, r); !ok {
		return
	}
	var req struct {
		Text    string `json:"text"`
		Project string `json:"project"`
		Model   string `json:"model"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	ch, err := s.Ask.WebChannelWith(req.Model)
	if err != nil {
		writeErr(w, askCode(err), err)
		return
	}
	x, err := s.Ask.ProposeIn(r.Context(), ch, req.Text, req.Project)
	if err != nil {
		// Without this line a refused message leaves no trace on the server. Never the text.
		slog.Warn("ask: message not answered", "status", askCode(err), "err", err)
		writeErr(w, askCode(err), err)
		return
	}
	writeJSON(w, map[string]any{"user": toAskMessage(x.User), "assistant": toAskMessage(x.Assistant)})
}

func (s *Server) askApply(w http.ResponseWriter, r *http.Request) {
	who, ok := s.askWho(w, r)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, errors.New("bad message id"))
		return
	}
	var c orchestrator.Choice
	if err := readJSON(r, &c); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// Git and Forgejo work must not stop half-way when the browser goes away.
	m, err := s.Ask.Apply(context.WithoutCancel(r.Context()), id, c, who)
	if err != nil {
		writeErr(w, askCode(err), err)
		return
	}
	writeJSON(w, map[string]any{"message": toAskMessage(m)})
}

func (s *Server) askClear(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.askWho(w, r); !ok {
		return
	}
	writeJSON(w, map[string]any{"thread": s.Ask.Clear()})
}

func (s *Server) askThreads(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.askWho(w, r); !ok {
		return
	}
	q := r.URL.Query().Get("q")
	if len(q) > 200 {
		writeErr(w, http.StatusBadRequest, errors.New("the search text is too long"))
		return
	}
	ts, err := s.Ask.Threads(q)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"threads": ts})
}

func (s *Server) askOpen(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.askWho(w, r); !ok {
		return
	}
	if err := s.Ask.OpenThread(r.PathValue("thread")); err != nil {
		writeErr(w, askCode(err), err)
		return
	}
	writeJSON(w, map[string]any{"thread": r.PathValue("thread")})
}

// askCode maps orchestrator errors to HTTP status codes.
func askCode(err error) int {
	switch {
	case errors.Is(err, orchestrator.ErrInvalid):
		return http.StatusBadRequest
	case errors.Is(err, orchestrator.ErrNotFound), errors.Is(err, projects.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, orchestrator.ErrNotProposed), errors.Is(err, backlog.ErrConflict):
		return http.StatusConflict
	case errors.Is(err, orchestrator.ErrUnavailable):
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}
