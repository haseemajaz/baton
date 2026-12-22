package web

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"baton/internal/connectors"
	"baton/internal/credentials"
	"baton/internal/dispatch"
	"baton/internal/runlog"
	"baton/internal/satellite"
)

// runLogMax bounds the log text of one response (as JSON).
const runLogMax = 60 << 10 // the rest of 64 KiB is for the other fields

type runLogJSON struct {
	RunID  string `json:"run_id"`
	ItemID string `json:"item_id"`
	State  string `json:"state"`
	// Running: the log may still grow; ask again from Next in a few seconds.
	Running bool `json:"running"`
	// More: there is more to read right now, from Next.
	More bool `json:"more"`
	// Earlier: the log starts before what this first answer shows (only its end is read).
	Earlier bool          `json:"earlier"`
	Missing bool          `json:"missing"`
	Next    int64         `json:"next"`
	Size    int64         `json:"size"`
	Lines   []runlog.Line `json:"lines"`
}

// runLog is GET /api/runs/{run}/log?offset=N: a piece of a run's log as short readable lines, secrets
// masked. Without an offset it starts near the log's end. Only the owner's browser session reads it.
func (s *Server) runLog(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.who(r); !ok {
		writeErr(w, http.StatusForbidden, errors.New("only the owner's browser session may read a run's log"))
		return
	}
	id, offset := r.PathValue("run"), runlog.Tail
	if v := r.URL.Query().Get("offset"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeErr(w, http.StatusBadRequest, errors.New("offset must be 0 or more"))
			return
		}
		offset = n
	}
	if !runlog.ValidID(id) {
		writeErr(w, http.StatusBadRequest, errors.New("bad run id"))
		return
	}
	run, err := dispatch.GetRunByID(s.DB, id)
	if errors.Is(err, dispatch.ErrNoRun) {
		s.otherRunLog(w, id)
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	var known []string
	if s.LogSecrets != nil {
		if known, err = s.LogSecrets(); err != nil {
			s.warn("run log "+id+": stored secrets", err)
			writeErr(w, http.StatusServiceUnavailable, errors.New("the log is not shown: a stored credential could not be read, so it could not be masked; see Baton's own log"))
			return
		}
	}
	d := s.Dispatcher
	if d == nil {
		d = &dispatch.Dispatcher{DB: s.DB, Cfg: s.Cfg}
	}
	c, err := d.RunLog(r.Context(), run, offset)
	if err != nil {
		s.warn("run log "+id, err)
		code, msg := http.StatusBadGateway, errors.New("the log could not be read; see Baton's own log")
		if errors.Is(err, dispatch.ErrNoRunLog) {
			code, msg = http.StatusServiceUnavailable, dispatch.ErrNoRunLog
		}
		writeErr(w, code, msg)
		return
	}
	running := run.State == dispatch.StateRunning
	lines, next := runlog.Format(c, known, runLogMax, running)
	if lines == nil {
		lines = []runlog.Line{}
	}
	writeJSON(w, runLogJSON{RunID: id, ItemID: run.ItemID, State: run.State, Running: running,
		// No progress means the rest is a line or a message still being written: ask again later, not at once.
		More: next < c.Size && (offset == runlog.Tail || next > offset),
		// Known only when this answer started at the end.
		Earlier: offset == runlog.Tail && c.Start > 0, Missing: c.Missing, Next: next, Size: c.Size, Lines: lines})
}

// otherRunLog answers for a run this machine did not execute: a satellite keeps its own logs. A run
// the server may not show (a work project with uploads off) gets the answer of an unknown one.
func (s *Server) otherRunLog(w http.ResponseWriter, id string) {
	runs, err := satellite.MacRuns(s.DB, s.Cfg, time.Unix(0, 0))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	for _, m := range runs {
		if m.RunID == id {
			writeErr(w, http.StatusConflict, fmt.Errorf("this run's log is on %s: open Baton there to read it", m.Device))
			return
		}
	}
	writeErr(w, http.StatusNotFound, errors.New("no such run"))
}

// ConnectorSecrets reads the connectors' stored secrets, to mask them in what Baton shows of a log. A
// secret that is not set is none; one that cannot be read is an error, it could not be masked.
func ConnectorSecrets(creds credentials.Store) func() ([]string, error) {
	return func() ([]string, error) {
		var out []string
		for _, kind := range connectors.Kinds {
			name, err := connectors.SecretFor(kind)
			if err != nil {
				continue // a kind that keeps no secret in Baton
			}
			v, err := creds.Get(name)
			if errors.Is(err, credentials.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
}
