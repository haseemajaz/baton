package web

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/schedule"
	"baton/internal/spending"
)

// One-off scheduled work and reminders (T-79). All of it is the owner's own: a device token can
// neither schedule nor read what he asked to be reminded of.

type reminderJSON struct {
	ID      int64  `json:"id"`
	Project string `json:"project"`
	Item    string `json:"item"`
	Text    string `json:"text"`
	// Due is written in the spending time zone, as the Start-at notes are.
	Due string `json:"due"`
	// Failed says why the last send did not work ("" = none failed).
	Failed string `json:"failed,omitempty"`
}

var reminderItemRe = regexp.MustCompile(`^[TD]-[0-9]{1,6}$`)

func (s *Server) zone() *time.Location { return spending.Location(s.DB, s.Cfg) }

func (s *Server) reminders(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.who(r); !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	pending, err := schedule.Pending(s.DB)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	sent, err := schedule.Sent(s.DB, s.now())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	loc := s.zone()
	view := func(rs []schedule.Reminder) []reminderJSON {
		out := []reminderJSON{}
		for _, x := range rs {
			out = append(out, reminderJSON{ID: x.ID, Project: x.Project, Item: x.Item, Text: x.Text, Due: x.Due.In(loc).Format(schedule.Layout), Failed: x.Failed})
		}
		return out
	}
	writeJSON(w, map[string]any{"reminders": view(pending), "sent": view(sent), "time_zone": loc.String()})
}

func (s *Server) addReminder(w http.ResponseWriter, r *http.Request) {
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	if s.Cfg.Role == config.RoleSatellite {
		writeErr(w, http.StatusBadRequest, errors.New("set reminders on the server: a satellite does not send them"))
		return
	}
	var req struct {
		Text    string `json:"text"`
		When    string `json:"when"`
		Project string `json:"project"`
		Item    string `json:"item"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	now := s.now()
	at, err := schedule.ParseWhen(req.When, now, s.zone())
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if s.CanRemind != nil && !s.CanRemind() {
		writeErr(w, http.StatusBadRequest, schedule.ErrNoChannel)
		return
	}
	rem := schedule.Reminder{Text: req.Text, Due: at, By: who, Item: strings.ToUpper(req.Item)}
	if req.Project != "" {
		p, err := s.writable(req.Project)
		if err != nil {
			writeErr(w, errCode(err), err)
			return
		}
		rem.Project = p.ID
		if rem.Item != "" && !hasItem(p, rem.Item) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("%s has no item %q", p.Name, clipID(rem.Item)))
			return
		}
	} else if rem.Item != "" {
		writeErr(w, http.StatusBadRequest, errors.New("an item needs its project"))
		return
	}
	rem, err = schedule.Add(s.DB, rem, now)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, map[string]any{"id": rem.ID, "due": at.Format(schedule.Layout)})
}

// hasItem reports that id is shaped like an item id and is an item of p.
func hasItem(p projects.Project, id string) bool {
	if !reminderItemRe.MatchString(id) {
		return false
	}
	doc, err := backlog.OpenStore(p.Path).Load()
	return err == nil && doc.Find(id) != nil
}

// clipID keeps a refused id short in the reply.
func clipID(id string) string {
	if r := []rune(id); len(r) > 12 {
		return string(r[:12]) + "..."
	}
	return id
}

func (s *Server) cancelReminder(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.who(r); !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err == nil {
		err = schedule.Cancel(s.DB, id, s.now())
	}
	switch {
	case errors.Is(err, schedule.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
	case err != nil:
		writeErr(w, http.StatusBadRequest, err)
	default:
		writeJSON(w, map[string]any{"ok": true})
	}
}

// startAt sets or (when "") removes the time before which the dispatcher does not start a task.
func (s *Server) startAt(w http.ResponseWriter, r *http.Request) {
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return
	}
	var req struct {
		When string `json:"when"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if _, mac := s.macProject(r.PathValue("project")); mac {
		writeErr(w, http.StatusBadRequest, errors.New("a start time cannot be set on a Mac's project from here"))
		return
	}
	p, err := s.writable(r.PathValue("project"))
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	now, loc := s.now(), s.zone()
	var at time.Time
	if strings.TrimSpace(req.When) != "" {
		if at, err = schedule.ParseWhen(req.When, now, loc); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
	}
	it, err := schedule.SetStart(s.deps(), p, r.PathValue("id"), at, now, loc, who)
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	waits, cycle := waitingFor(p, it.ID)
	writeJSON(w, map[string]any{"item": toItemJSON(p, it, waits, cycle)})
}
