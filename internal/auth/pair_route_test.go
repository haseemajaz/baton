package auth

import (
	"encoding/json"
	"net/http"
	"testing"

	"baton/internal/config"
	"baton/internal/satellite"
	"baton/internal/web"
)

// TestPairRoutesBehindAccess wires the real satellite routes behind the
// middleware: the pairing-code exchange (/api/sat/pair) needs the Access
// service token and no device token; the owner's browser session cannot call
// it, and the service token cannot create codes (/api/devices/pair).
func TestPairRoutesBehindAccess(t *testing.T) {
	s := newStack(t)
	cfg := config.Default()
	cfg.Role = config.RoleServer
	cfg.Server.PublicHost = testHost
	sat := &satellite.Server{DB: s.st.DB, Cfg: cfg, Now: s.c.Now}
	srv := &web.Server{DB: s.st.DB, Cfg: cfg, Port: 7420, Now: s.c.Now,
		Routes: []func(*http.ServeMux){(&Handlers{Store: s.st, Role: config.RoleServer}).Register, sat.Routes},
		Wrap:   Middleware(s.a, s.st, DefaultPublicPaths)}
	srv.Identity = func(r *http.Request) (string, bool) {
		id, ok := IdentityFrom(r.Context())
		if !ok || id.Service || id.Email == "" {
			return "", false
		}
		return id.Email, true
	}
	sat.Identity = srv.Identity
	// As buildServe wires it: device changes need a passkey session.
	sat.Passkey = func(r *http.Request) bool {
		id, ok := IdentityFrom(r.Context())
		return ok && !id.Service && id.LoginMethod == MethodPasskey
	}
	s.h = srv.Handler()
	totp := s.login(t)
	svc := s.serviceToken(t)
	if rec := s.do(t, "POST", "/api/devices/pair", `{"name":"laptop"}`, s.userToken(t), totp); rec.Code != http.StatusForbidden {
		t.Fatalf("TOTP session on /api/devices/pair: %d %s", rec.Code, rec.Body)
	}
	session, err := s.st.NewSessionVia("test browser", MethodPasskey)
	if err != nil {
		t.Fatal(err)
	}

	// The service token cannot create a pairing code.
	if rec := s.do(t, "POST", "/api/devices/pair", `{"name":"laptop"}`, svc, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("service token on /api/devices/pair: %d %s", rec.Code, rec.Body)
	}
	rec := s.do(t, "POST", "/api/devices/pair", `{"name":"laptop"}`, s.userToken(t), session)
	if rec.Code != http.StatusOK {
		t.Fatalf("browser pair code: %d %s", rec.Code, rec.Body)
	}
	var pc satellite.PairCodeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &pc); err != nil {
		t.Fatal(err)
	}
	body := `{"code":"` + pc.Code + `"}`
	// The owner's browser session is not a satellite: refused before the handler
	// (the code stays unused).
	if rec := s.do(t, "POST", "/api/sat/pair", body, s.userToken(t), session); rec.Code != http.StatusForbidden {
		t.Fatalf("browser on /api/sat/pair: %d %s", rec.Code, rec.Body)
	}
	// No Access identity at all: refused.
	if rec := s.do(t, "POST", "/api/sat/pair", body, "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("no identity on /api/sat/pair: %d %s", rec.Code, rec.Body)
	}
	// The service identity reaches the handler without a device token.
	rec = s.do(t, "POST", "/api/sat/pair", body, svc, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("service on /api/sat/pair: %d %s", rec.Code, rec.Body)
	}
	var sp satellite.SatPairResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sp); err != nil || sp.Token == "" || sp.Name != "laptop" {
		t.Fatalf("pair answer %s (%v)", rec.Body, err)
	}
}
