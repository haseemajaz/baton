package satellite

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNormalizePairCode(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"ABCDE-FGH12", "ABCDEFGH12", true},
		{"abcde-fgh12", "ABCDEFGH12", true},
		{"abcdefgh12", "ABCDEFGH12", true},
		{" ab cde-fgh12 ", "ABCDEFGH12", true},
		{"IIIII-LLLLL", "1111111111", true},
		{"ooooo-OOOOO", "0000000000", true},
		{"ABCDE-FGH1", "", false},       // too short
		{"ABCDE-FGH123", "", false},     // too long
		{"ABCDE-FGHU2", "", false},      // U is not Crockford
		{"ABCDE_FGH12", "", false},      // underscore
		{"ABCDE-FGH1\u00e9", "", false}, // non-ASCII
		{"", "", false},
	} {
		got, ok := NormalizePairCode(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("NormalizePairCode(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestPairCodeLifecycle(t *testing.T) {
	e := newServerEnv(t)
	code, exp, err := e.srv.NewPairCode("work-mac", "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != 11 || code[5] != '-' {
		t.Fatalf("code %q: want XXXXX-XXXXX", code)
	}
	if got := exp.Sub(e.now); got != PairCodeTTL {
		t.Fatalf("expires in %v, want %v", got, PairCodeTTL)
	}
	// Only the hash is stored, never the code.
	var hash, name, by string
	if err := e.db.QueryRow(`SELECT hash, name, created_by FROM pair_codes`).Scan(&hash, &name, &by); err != nil {
		t.Fatal(err)
	}
	canon, _ := NormalizePairCode(code)
	if hash != hashToken(canon) || strings.Contains(hash, canon) || name != "work-mac" || by != "owner@example.com" {
		t.Fatalf("row = %q %q %q", hash, name, by)
	}

	// Lower case without the dash works once.
	id, token, gotName, err := e.srv.RedeemPairCode(strings.ToLower(strings.ReplaceAll(code, "-", "")))
	if err != nil {
		t.Fatal(err)
	}
	if gotName != "work-mac" || !strings.HasPrefix(id, "d-") {
		t.Fatalf("redeem = %q %q", id, gotName)
	}
	if dev, ok := TokenDevice(token); !ok || dev != id {
		t.Fatalf("token for %q, want %q", dev, id)
	}
	if _, err := e.srv.authenticate("Bearer " + token); err != nil {
		t.Fatalf("new token rejected: %v", err)
	}
	if _, _, _, err := e.srv.RedeemPairCode(code); !errors.Is(err, ErrBadPairCode) {
		t.Fatalf("second redeem: %v, want ErrBadPairCode", err)
	}
	var devID string
	_ = e.db.QueryRow(`SELECT device_id FROM pair_codes`).Scan(&devID)
	if devID != id {
		t.Fatalf("code row device = %q, want %q", devID, id)
	}
}

func TestPairCodeExpires(t *testing.T) {
	e := newServerEnv(t)
	code, _, err := e.srv.NewPairCode("mac2", "m")
	if err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(PairCodeTTL + time.Second)
	if _, _, _, err := e.srv.RedeemPairCode(code); !errors.Is(err, ErrBadPairCode) {
		t.Fatalf("expired redeem: %v", err)
	}
}

func TestPairCodeBadName(t *testing.T) {
	e := newServerEnv(t)
	for _, n := range []string{"", "   ", "a\nb", strings.Repeat("x", 65)} {
		if _, _, err := e.srv.NewPairCode(n, "m"); err == nil {
			t.Errorf("name %q accepted", n)
		}
	}
}

func TestPairCodeConcurrentRedeemYieldsOneToken(t *testing.T) {
	e := newServerEnv(t)
	code, _, err := e.srv.NewPairCode("mac3", "m")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, _, err := e.srv.RedeemPairCode(code); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	var n int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM devices WHERE name = 'mac3'`).Scan(&n)
	if wins != 1 || n != 1 {
		t.Fatalf("wins = %d, devices = %d; want 1 and 1", wins, n)
	}
}

func TestPairCodeCreateRateLimit(t *testing.T) {
	e := newServerEnv(t)
	for i := range pairCreateLimit {
		if _, _, err := e.srv.NewPairCode("m", "m"); err != nil {
			t.Fatalf("code %d: %v", i, err)
		}
	}
	if _, _, err := e.srv.NewPairCode("m", "m"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("over the limit: %v", err)
	}
	e.now = e.now.Add(pairCreateWindow + time.Second)
	if _, _, err := e.srv.NewPairCode("m", "m"); err != nil {
		t.Fatalf("after an hour: %v", err)
	}
}

func TestPairRedeemLockout(t *testing.T) {
	e := newServerEnv(t)
	good, _, err := e.srv.NewPairCode("mac4", "m")
	if err != nil {
		t.Fatal(err)
	}
	for i := range pairFailLimit {
		if _, _, _, err := e.srv.RedeemPairCode("ZZZZZ-ZZZZZ"); !errors.Is(err, ErrBadPairCode) {
			t.Fatalf("failure %d: %v", i, err)
		}
	}
	if _, _, _, err := e.srv.RedeemPairCode("not a code"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("failure over the limit: %v", err)
	}
	// Locked: even the right code is refused.
	if _, _, _, err := e.srv.RedeemPairCode(good); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("locked redeem: %v", err)
	}
	e.now = e.now.Add(pairFailWindow + time.Second)
	if _, _, _, err := e.srv.RedeemPairCode(good); !errors.Is(err, ErrBadPairCode) {
		// 15 min + 1 s later the code (10 min) has expired too.
		t.Fatalf("after the window: %v", err)
	}
}

func TestPairHandlers(t *testing.T) {
	e := newServerEnv(t)
	e.srv.Cfg.Server.PublicHost = "baton.example.com"
	e.srv.Cfg.Server.AccessServiceClientID = "id.access"

	code, body := doReq(t, e.ts.URL, "", http.MethodPost, "/api/devices/pair", map[string]any{"name": "laptop"})
	if code != http.StatusOK {
		t.Fatalf("pair code: %d %s", code, body)
	}
	var pc PairCodeResponse
	if err := json.Unmarshal(body, &pc); err != nil {
		t.Fatal(err)
	}
	if pc.Name != "laptop" || pc.ServerURL != "https://baton.example.com" || !pc.AccessConfigured ||
		pc.JoinCommand != "baton satellite join --server https://baton.example.com --code "+pc.Code ||
		pc.AccessCommand != "baton satellite access" {
		t.Fatalf("pair code answer = %+v", pc)
	}
	if !pc.AccessNeeded {
		t.Fatalf("behind Cloudflare Access the answer must ask for the service token: %+v", pc)
	}
	var audit string
	_ = e.db.QueryRow(`SELECT text FROM events WHERE kind = 'device' ORDER BY id DESC LIMIT 1`).Scan(&audit)
	if !strings.Contains(audit, "laptop") || !strings.Contains(audit, "owner@example.com") || strings.Contains(audit, pc.Code) {
		t.Fatalf("audit = %q", audit)
	}

	// The exchange needs no device token.
	code, body = doReq(t, e.ts.URL, "", http.MethodPost, "/api/sat/pair", SatPairRequest{Code: pc.Code})
	if code != http.StatusOK {
		t.Fatalf("sat pair: %d %s", code, body)
	}
	var sp SatPairResponse
	if err := json.Unmarshal(body, &sp); err != nil {
		t.Fatal(err)
	}
	if sp.Name != "laptop" || sp.ServerURL != "https://baton.example.com" || !strings.HasPrefix(sp.Token, "bt1."+sp.DeviceID+".") {
		t.Fatalf("sat pair answer = %+v", sp)
	}
	_ = e.db.QueryRow(`SELECT text FROM events WHERE kind = 'device' ORDER BY id DESC LIMIT 1`).Scan(&audit)
	if !strings.Contains(audit, sp.DeviceID) || strings.Contains(audit, sp.Token) {
		t.Fatalf("audit = %q", audit)
	}
	// Used: the same generic answer as an unknown code.
	code, body = doReq(t, e.ts.URL, "", http.MethodPost, "/api/sat/pair", SatPairRequest{Code: pc.Code})
	if code != http.StatusBadRequest || !strings.Contains(string(body), "pairing code unknown, used or expired") {
		t.Fatalf("reuse: %d %s", code, body)
	}
	code, body = doReq(t, e.ts.URL, "", http.MethodPost, "/api/sat/pair", SatPairRequest{Code: "garbage"})
	if code != http.StatusBadRequest || !strings.Contains(string(body), "pairing code unknown, used or expired") {
		t.Fatalf("garbage: %d %s", code, body)
	}
	for range pairFailLimit {
		doReq(t, e.ts.URL, "", http.MethodPost, "/api/sat/pair", SatPairRequest{Code: "ZZZZZ-ZZZZZ"})
	}
	if code, _ = doReq(t, e.ts.URL, "", http.MethodPost, "/api/sat/pair", SatPairRequest{Code: "ZZZZZ-ZZZZZ"}); code != http.StatusTooManyRequests {
		t.Fatalf("lockout: %d", code)
	}

	// The device list says online after a request with the new token.
	if code, _ := doReq(t, e.ts.URL, sp.Token, http.MethodGet, "/api/sat/commands", nil); code != http.StatusOK {
		t.Fatalf("new token: %d", code)
	}
	code, body = doReq(t, e.ts.URL, "", http.MethodGet, "/api/devices", nil)
	var dl struct {
		Devices []deviceJSON `json:"devices"`
	}
	if err := json.Unmarshal(body, &dl); err != nil || code != http.StatusOK {
		t.Fatalf("devices: %d %s", code, body)
	}
	online := map[string]bool{}
	for _, d := range dl.Devices {
		online[d.ID] = d.Online
	}
	if !online[sp.DeviceID] {
		t.Fatalf("new device not online: %s", body)
	}
	e.now = e.now.Add(OnlineWindow + time.Second)
	_, body = doReq(t, e.ts.URL, "", http.MethodGet, "/api/devices", nil)
	if strings.Contains(string(body), `"online":true`) {
		t.Fatalf("stale device still online: %s", body)
	}
}

func TestPairHandlersNeedIdentity(t *testing.T) {
	e := newServerEnv(t)
	e.srv.Identity = func(*http.Request) (string, bool) { return "", false }
	if code, _ := doReq(t, e.ts.URL, "", http.MethodPost, "/api/devices/pair", map[string]any{"name": "x"}); code != http.StatusForbidden {
		t.Fatalf("pair code without identity: %d", code)
	}
	if code, _ := doReq(t, e.ts.URL, "", http.MethodPost, "/api/devices/"+e.device+"/revoke", map[string]any{}); code != http.StatusForbidden {
		t.Fatalf("revoke without identity: %d", code)
	}
	e.srv.Identity = nil
	if code, _ := doReq(t, e.ts.URL, "", http.MethodPost, "/api/devices/pair", map[string]any{"name": "x"}); code != http.StatusForbidden {
		t.Fatalf("pair code with nil identity: %d", code)
	}
	e.srv.Identity = func(*http.Request) (string, bool) { return "m", true }
	// The owner, but signed in with TOTP or a recovery code: no device changes.
	for _, pk := range []func(*http.Request) bool{nil, func(*http.Request) bool { return false }} {
		e.srv.Passkey = pk
		if code, body := doReq(t, e.ts.URL, "", http.MethodPost, "/api/devices/pair", map[string]any{"name": "x"}); code != http.StatusForbidden || !strings.Contains(string(body), "passkey") {
			t.Fatalf("pair code without a passkey session: %d %s", code, body)
		}
		if code, _ := doReq(t, e.ts.URL, "", http.MethodPost, "/api/devices/"+e.device+"/revoke", map[string]any{}); code != http.StatusForbidden {
			t.Fatalf("revoke without a passkey session: %d", code)
		}
	}
	e.srv.Passkey = func(*http.Request) bool { return true }
	if code, _ := doReq(t, e.ts.URL, "", http.MethodPost, "/api/devices/pair", map[string]any{"name": ""}); code != http.StatusBadRequest {
		t.Fatalf("empty name: %d", code)
	}
	for range pairCreateLimit {
		doReq(t, e.ts.URL, "", http.MethodPost, "/api/devices/pair", map[string]any{"name": "x"})
	}
	if code, _ := doReq(t, e.ts.URL, "", http.MethodPost, "/api/devices/pair", map[string]any{"name": "x"}); code != http.StatusTooManyRequests {
		t.Fatalf("create limit: %d", code)
	}
	if code, _ := doReq(t, e.ts.URL, "", http.MethodPost, "/api/devices/"+e.device+"/revoke", map[string]any{}); code != http.StatusOK {
		t.Fatalf("revoke: %d", code)
	}
	var audit string
	_ = e.db.QueryRow(`SELECT text FROM events WHERE kind = 'device' ORDER BY id DESC LIMIT 1`).Scan(&audit)
	if !strings.Contains(audit, "revoked by m") || !strings.Contains(audit, e.device) {
		t.Fatalf("revoke audit = %q", audit)
	}
}

// TestPairCodeWithoutAccess: without Cloudflare Access (server.identity = "passkey", T-54) a device needs only its
// device token, so the answer asks for no service token.
func TestPairCodeWithoutAccess(t *testing.T) {
	e := newServerEnv(t)
	e.srv.Cfg.Server.PublicHost = "baton.example.com"
	e.srv.Cfg.Server.Identity = "passkey"
	code, body := doReq(t, e.ts.URL, "", http.MethodPost, "/api/devices/pair", map[string]any{"name": "laptop"})
	if code != http.StatusOK {
		t.Fatalf("pair code: %d %s", code, body)
	}
	var pc PairCodeResponse
	if err := json.Unmarshal(body, &pc); err != nil {
		t.Fatal(err)
	}
	if pc.AccessNeeded || pc.AccessCommand != "" || pc.JoinCommand == "" {
		t.Fatalf("pair code answer without Access = %+v", pc)
	}
}
