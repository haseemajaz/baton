package web

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strconv"
	"sync"
	"time"

	"baton/internal/config"
	"baton/internal/planlimits"
	"baton/internal/satellite"
)

// Where labels.
const (
	WhereVM    = "VM"
	whereLocal = "this machine"
	defaultMac = "Mac"
)

// SatelliteOnline is how recently a satellite must have been seen to count
// as online (it pushes and polls every 15 s).
const SatelliteOnline = satellite.OnlineWindow

// ownWhere names this machine: the VM in the server role, the device name
// (default "Mac") on a satellite, "this machine" in the local role.
func (s *Server) ownWhere() string {
	switch s.Cfg.Role {
	case config.RoleServer:
		return WhereVM
	case config.RoleSatellite:
		if s.Cfg.Satellite.Device != "" {
			return s.Cfg.Satellite.Device
		}
		return defaultMac
	}
	return whereLocal
}

// roleWhere is ownWhere in the server and satellite roles and "" in the
// local role, where the field is left out.
func (s *Server) roleWhere() string {
	if s.Cfg.Role != config.RoleServer && s.Cfg.Role != config.RoleSatellite {
		return ""
	}
	return s.ownWhere()
}

// whereOf names a data source: "" is this machine, planlimits.SourceServer
// the server (satellite role), anything else a device id (server role).
func (s *Server) whereOf(source string, names map[string]string) string {
	switch {
	case source == "":
		return s.ownWhere()
	case source == planlimits.SourceServer:
		return WhereVM
	case names[source] != "":
		return names[source]
	}
	return source
}

// deviceNames maps paired device ids to their names (server role).
func (s *Server) deviceNames() map[string]string {
	out := map[string]string{}
	rows, err := s.DB.Query(`SELECT id, COALESCE(name, id) FROM devices`)
	if err != nil {
		s.warn("device names", err)
		return out
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) == nil {
			out[id] = name
		}
	}
	return out
}

// Runner states for the health strip.
const (
	RunnerOn          = "on"
	RunnerOff         = "off"
	RunnerUnreachable = "unreachable"
)

// runnerProbeTTL bounds how often the runner socket is asked.
const runnerProbeTTL = 10 * time.Second

type runnerProbe struct {
	mu     sync.Mutex
	at     time.Time
	state  string
	detail string
}

// runnerStatus asks the runner which runs it executes (a cheap call on its
// socket, at most every 10 s): on when it answers within 2 s, off when no
// runner is wired or its socket does not exist, unreachable otherwise.
func (s *Server) runnerStatus(now time.Time) (state, detail string) {
	s.probe.mu.Lock()
	defer s.probe.mu.Unlock()
	if !s.probe.at.IsZero() && now.Sub(s.probe.at) < runnerProbeTTL {
		return s.probe.state, s.probe.detail
	}
	state, detail = s.probeRunner()
	s.probe.at, s.probe.state, s.probe.detail = now, state, detail
	return state, detail
}

func (s *Server) probeRunner() (string, string) {
	if s.Dispatcher == nil || s.Dispatcher.Remote == nil {
		return RunnerOff, "no runner configured"
	}
	if sock := s.Cfg.Server.RunnerSocket; sock != "" {
		if _, err := os.Stat(sock); errors.Is(err, fs.ErrNotExist) {
			return RunnerOff, "socket " + sock + " missing (baton-runner.socket stopped?)"
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	runs, err := s.Dispatcher.Remote.Alive(ctx)
	if err != nil {
		return RunnerUnreachable, "no answer on the runner socket"
	}
	if len(runs) == 1 {
		return RunnerOn, "1 run"
	}
	return RunnerOn, strconv.Itoa(len(runs)) + " runs"
}

// links is the connection part of GET /api/system: each paired satellite
// (server role), the agent runner (server role), the server (satellite role).
func (s *Server) links(now time.Time) map[string]any {
	out := map[string]any{}
	switch s.Cfg.Role {
	case config.RoleServer:
		sats := []map[string]any{}
		devs, err := (&satellite.Server{DB: s.DB}).Devices()
		if err != nil {
			s.warn("devices", err)
		}
		for _, d := range devs {
			if d.Revoked {
				continue
			}
			online := d.LastSeen != nil && now.Sub(*d.LastSeen) <= SatelliteOnline
			var seen *string
			if d.LastSeen != nil {
				seen = rfc(*d.LastSeen)
			}
			sats = append(sats, map[string]any{"id": d.ID, "name": d.Name, "online": online, "last_seen": seen})
		}
		out["satellites"] = sats
		st, detail := s.runnerStatus(now)
		out["runner"] = map[string]any{"state": st, "detail": detail}
	case config.RoleSatellite:
		l := satellite.Link(s.DB)
		state := "unreachable"
		if l.Connected {
			state = "connected"
		} else if l.LastOK.IsZero() && l.LastFail.IsZero() {
			state = "unknown"
		}
		out["server"] = map[string]any{"state": state, "last_ok": rfc(l.LastOK), "last_fail": rfc(l.LastFail), "error": l.Error}
	}
	return out
}
