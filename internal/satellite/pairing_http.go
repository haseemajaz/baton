package satellite

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"baton/internal/config"
	"baton/internal/events"
)

// errNotOwner refuses a device write without the owner's browser identity.
var errNotOwner = errors.New("only the owner's browser session may change devices")

// who names the owner for a browser write; false without an identity (fail
// closed: no Identity function refuses too).
func (s *Server) who(r *http.Request) (string, bool) {
	if s.Identity == nil {
		return "", false
	}
	return s.Identity(r)
}

var errNeedPasskey = errors.New("changing devices needs a session signed in with a passkey: sign out and sign in again with your passkey")

// writer is who for device writes (pairing codes, revoke): The owner's
// identity in a passkey session; it answers 403 itself otherwise.
func (s *Server) writer(w http.ResponseWriter, r *http.Request) (string, bool) {
	who, ok := s.who(r)
	if !ok {
		writeErr(w, http.StatusForbidden, errNotOwner)
		return "", false
	}
	if s.Passkey == nil || !s.Passkey(r) {
		writeErr(w, http.StatusForbidden, errNeedPasskey)
		return "", false
	}
	return who, true
}

// audit records a device event (never a code or token).
func (s *Server) audit(text string) {
	if err := events.Record(s.DB, "device", "", text); err != nil {
		s.log().Warn("device audit event", "error", err)
	}
}

// deviceName returns a device's name, or "" when unknown.
func (s *Server) deviceName(id string) string {
	var name string
	_ = s.DB.QueryRow(`SELECT name FROM devices WHERE id = ?`, id).Scan(&name)
	return name
}

// serverURL is the URL a new satellite talks to ("" without a public host).
func (s *Server) serverURL() string {
	if s.Cfg.Server.PublicHost == "" {
		return ""
	}
	return "https://" + s.Cfg.Server.PublicHost
}

// PairCodeResponse answers POST /api/devices/pair.
type PairCodeResponse struct {
	Code        string `json:"code"`
	Expires     string `json:"expires"`
	Name        string `json:"name"`
	ServerURL   string `json:"server_url"`
	JoinCommand string `json:"join_command"`
	// AccessNeeded: the server is behind Cloudflare Access, so the device must store a service token
	// (AccessCommand) and Access must know its client id (AccessConfigured). Without Access (T-54) all three are off.
	AccessNeeded     bool   `json:"access_needed"`
	AccessCommand    string `json:"access_command"`
	AccessConfigured bool   `json:"access_configured"`
}

// SatPairRequest and SatPairResponse are POST /api/sat/pair.
type SatPairRequest struct {
	Code string `json:"code"`
}

// SatPairResponse carries the new device token (shown to the satellite
// once; only its hash is kept).
type SatPairResponse struct {
	DeviceID  string `json:"device_id"`
	Token     string `json:"token"`
	Name      string `json:"name"`
	ServerURL string `json:"server_url"`
}

// handlePairCode creates a one-time pairing code (browser, the owner only).
func (s *Server) handlePairCode(w http.ResponseWriter, r *http.Request) {
	who, ok := s.writer(w, r)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &req, 4<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	code, expires, err := s.NewPairCode(req.Name, who)
	switch {
	case errors.Is(err, ErrRateLimited):
		writeErr(w, http.StatusTooManyRequests, errors.New("too many pairing codes this hour; try again later"))
		return
	case err != nil:
		if _, verr := validDeviceName(req.Name); verr != nil {
			writeErr(w, http.StatusBadRequest, verr)
			return
		}
		s.log().Error("pairing code", "error", err)
		writeErr(w, http.StatusInternalServerError, errors.New("pairing code not created"))
		return
	}
	name, _ := validDeviceName(req.Name)
	s.audit(fmt.Sprintf("pairing code for device %q created by %s (valid 10 minutes)", name, who))
	url := s.serverURL()
	server := url
	if server == "" {
		server = "https://<server>"
	}
	w.Header().Set("Cache-Control", "no-store") // the code is a credential for 10 minutes
	resp := PairCodeResponse{
		Code: code, Expires: expires.UTC().Format(time.RFC3339), Name: name, ServerURL: url,
		JoinCommand: "baton satellite join --server " + server + " --code " + code,
	}
	if s.Cfg.Server.IdentityMode() != config.IdentityPasskey {
		resp.AccessNeeded = true
		resp.AccessCommand = "baton satellite access"
		resp.AccessConfigured = s.Cfg.Server.AccessServiceClientID != ""
	}
	writeJSON(w, resp)
}

// handleSatPair exchanges a pairing code for a device token. It needs no
// device token; behind Cloudflare Access, Access demands the service token on /api/sat/*. Without Access (T-54)
// the route is open to the internet: the code (10 characters, 10 minutes, once) and the global failure limit
// guard it.
func (s *Server) handleSatPair(w http.ResponseWriter, r *http.Request) {
	var req SatPairRequest
	if err := readJSON(r, &req, 4<<10); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	id, token, name, err := s.RedeemPairCode(req.Code)
	switch {
	case errors.Is(err, ErrRateLimited):
		writeErr(w, http.StatusTooManyRequests, err)
		return
	case errors.Is(err, ErrBadPairCode):
		writeErr(w, http.StatusBadRequest, err)
		return
	case err != nil:
		s.log().Error("pairing", "error", err)
		writeErr(w, http.StatusInternalServerError, errors.New("pairing failed, retry"))
		return
	}
	s.audit(fmt.Sprintf("device %s (%s) paired with a pairing code", id, name))
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, SatPairResponse{DeviceID: id, Token: token, Name: name, ServerURL: s.serverURL()})
}
