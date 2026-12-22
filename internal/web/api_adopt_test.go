package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"baton/internal/config"
	"baton/internal/gitsync"
)

// fakeAdopter records what the route asked and answers a canned report or error.
type fakeAdopter struct {
	reqs []gitsync.AdoptRequest
	rep  gitsync.AdoptReport
	err  error
}

func (f *fakeAdopter) Adopt(_ context.Context, req gitsync.AdoptRequest) (gitsync.AdoptReport, error) {
	f.reqs = append(f.reqs, req)
	rep := f.rep
	rep.Applied = req.Apply && f.err == nil
	return rep, f.err
}

func newAdoptEnv(t *testing.T) (*holdEnv, *fakeAdopter) {
	t.Helper()
	e := newHoldEnv(t)
	f := &fakeAdopter{rep: gitsync.AdoptReport{Key: "exampleorg/lead-engine", Owner: "exampleorg", Name: "lead-engine", Base: "server-production-state",
		Backlog: gitsync.BacklogCreate, Digest: "abc", Steps: []string{"clone"}}}
	e.s.Adopter = f
	e.h = e.s.Handler()
	return e, f
}

// moveRef is the body of a pending-move cancel for the repo ref.
func moveRef(ref string) string { return fmt.Sprintf(`{%q: %q}`, "key", ref) }

const adoptPath = "/api/projects/adopt"

// The preview needs the owner's browser identity but no passkey and changes nothing; applying needs the passkey
// session too, is audited when refused, and reaches the adopter with the digest and who asked.
func TestAdoptRouteIdentityAndPasskey(t *testing.T) {
	e, f := newAdoptEnv(t)
	preview := `{"repo":"exampleorg/lead-engine"}`
	confirm := `{"repo":"exampleorg/lead-engine","confirm":true,"digest":"abc"}`

	e.identity = false
	for _, body := range []string{preview, confirm} {
		if rec := do(t, e.h, "POST", adoptPath, body); rec.Code != http.StatusForbidden {
			t.Fatalf("without Alex's identity: %d %s", rec.Code, rec.Body)
		}
	}
	e.identity = true

	e.passkey = false // a TOTP or recovery-code session
	rec := do(t, e.h, "POST", adoptPath, preview)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview without a passkey: %d %s", rec.Code, rec.Body)
	}
	var rep gitsync.AdoptReport
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil || rep.Base != "server-production-state" || rep.Applied || rep.Refusals == nil {
		t.Fatalf("preview = %+v %v (%s)", rep, err, rec.Body)
	}
	if len(f.reqs) != 1 || f.reqs[0].Apply || f.reqs[0].Who != "owner@example.com" {
		t.Fatalf("adopter calls = %+v", f.reqs)
	}
	if rec := do(t, e.h, "POST", adoptPath, confirm); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "passkey") {
		t.Fatalf("confirm without a passkey: %d %s", rec.Code, rec.Body)
	}
	if len(f.reqs) != 1 {
		t.Fatal("a session without a passkey reached the adopter")
	}
	if evs := e.eventsOf(t, "home_adopt"); len(evs) != 1 || !strings.Contains(evs[0], "refused") || !strings.Contains(evs[0], "owner@example.com") {
		t.Fatalf("audit events = %v", evs)
	}

	e.passkey = true
	if rec := do(t, e.h, "POST", adoptPath, confirm); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"applied":true`) {
		t.Fatalf("confirm with a passkey: %d %s", rec.Code, rec.Body)
	}
	if got := f.reqs[len(f.reqs)-1]; !got.Apply || got.Digest != "abc" || got.Repo != "exampleorg/lead-engine" || got.Who != "owner@example.com" {
		t.Fatalf("applied request = %+v", got)
	}
}

// Refusals are a 200 report in the preview (the UI shows them) and a 422 when applying; a changed repo is
// a 409; any other failure is a 502 without the internals; bad bodies are 400.
func TestAdoptRouteOutcomes(t *testing.T) {
	e, f := newAdoptEnv(t)
	f.rep = gitsync.AdoptReport{Key: "exampleorg/x", Refusals: []string{"exampleorg/x mentions Yonder"}}
	f.err = fmt.Errorf("%w: exampleorg/x mentions Yonder", gitsync.ErrAdoptRefused)
	if rec := do(t, e.h, "POST", adoptPath, `{"repo":"exampleorg/x"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "mentions Yonder") {
		t.Fatalf("refused preview: %d %s", rec.Code, rec.Body)
	}
	rec := do(t, e.h, "POST", adoptPath, `{"repo":"exampleorg/x","confirm":true,"digest":"d"}`)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), `"error"`) || !strings.Contains(rec.Body.String(), `"report"`) {
		t.Fatalf("refused apply: %d %s", rec.Code, rec.Body)
	}
	f.err = gitsync.ErrAdoptChanged
	if rec := do(t, e.h, "POST", adoptPath, `{"repo":"exampleorg/x","confirm":true,"digest":"old"}`); rec.Code != http.StatusConflict {
		t.Fatalf("changed repo: %d %s", rec.Code, rec.Body)
	}
	f.err = errors.New("forgejo: Get https://secret-host/api: dial tcp: connection refused")
	if rec := do(t, e.h, "POST", adoptPath, `{"repo":"exampleorg/x"}`); rec.Code != http.StatusBadGateway {
		t.Fatalf("failure: %d %s", rec.Code, rec.Body)
	}
	// Applying needs the digest of the preview, so a changed repo is never adopted blindly.
	f.err = nil
	n := len(f.reqs)
	for _, body := range []string{`{"repo":"exampleorg/x","confirm":true}`, `{"repo":"exampleorg/x","confirm":true,"digest":"  "}`} {
		if rec := do(t, e.h, "POST", adoptPath, body); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "digest") {
			t.Fatalf("confirm without a digest: %d %s", rec.Code, rec.Body)
		}
	}
	if len(f.reqs) != n {
		t.Fatal("a confirm without a digest reached the adopter")
	}
	for _, body := range []string{``, `{}`, `{"repo":"  "}`, `not json`} {
		if rec := do(t, e.h, "POST", adoptPath, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("body %q: %d %s", body, rec.Code, rec.Body)
		}
	}
	e.s.Adopter = nil
	e.h = e.s.Handler()
	if rec := do(t, e.h, "POST", adoptPath, `{"repo":"a/b"}`); rec.Code != http.StatusNotImplemented {
		t.Fatalf("no adopter: %d %s", rec.Code, rec.Body)
	}
}

// Only the server role adopts: the local and satellite roles answer 409.
func TestAdoptRouteServerRoleOnly(t *testing.T) {
	e, f := newAdoptEnv(t)
	e.s.Cfg.Role = config.RoleLocal
	e.h = e.s.Handler()
	if rec := do(t, e.h, "POST", adoptPath, `{"repo":"exampleorg/lead-engine"}`); rec.Code != http.StatusConflict {
		t.Fatalf("local role: %d %s", rec.Code, rec.Body)
	}
	if len(f.reqs) != 0 {
		t.Fatal("the local role reached the adopter")
	}
}

// The project detail names the base branch of a server-homed project.
func TestProjectDetailShowsTheBaseBranch(t *testing.T) {
	e, _ := newAdoptEnv(t)
	if _, err := e.s.DB.Exec(`UPDATE project_home SET forgejo_repo = 'labs/labs', base_branch = 'dev' WHERE project_id = ?`, e.a); err != nil {
		t.Fatal(err)
	}
	rec := do(t, e.h, "GET", "/api/projects/"+e.a, "")
	var d struct {
		Repo       string `json:"repo"`
		BaseBranch string `json:"base_branch"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || d.Repo != "labs/labs" || d.BaseBranch != "dev" {
		t.Fatalf("detail = %+v %v (%s)", d, err, rec.Body)
	}
}

// The pending home moves are listed (stale ones flagged) and one can be cancelled by the owner's browser
// session without a passkey: it removes something waiting, starts nothing, and is audited.
func TestPendingMovesListAndCancel(t *testing.T) {
	e, _ := newAdoptEnv(t)
	now := e.s.now().Unix()
	for _, q := range []string{
		`INSERT INTO home_moves (key, device, local_id, created, base_branch) VALUES ('exampleorg/lead-engine', 'd-mac', 'mac-pl', ` + strconv.FormatInt(now-60, 10) + `, 'server-production-state')`,
		`INSERT INTO home_moves (key, device, local_id, created) VALUES ('labs/labs', 'd-mac', 'mac-s', 1)`,
	} {
		if _, err := e.s.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	rec := do(t, e.h, "GET", "/api/projects/pending-moves", "")
	var list struct {
		Moves []gitsync.PendingMove `json:"moves"`
		TTL   int                   `json:"ttl_minutes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || rec.Code != http.StatusOK || len(list.Moves) != 2 || list.TTL != 60 {
		t.Fatalf("list: %d %+v %v (%s)", rec.Code, list, err, rec.Body)
	}
	if list.Moves[0].Key != "labs/labs" || !list.Moves[0].Stale || list.Moves[1].Stale || list.Moves[1].Base != "server-production-state" {
		t.Fatalf("moves = %+v", list.Moves)
	}

	cancel := "/api/projects/pending-moves/cancel"
	e.identity = false
	if rec := do(t, e.h, "POST", cancel, moveRef("labs/labs")); rec.Code != http.StatusForbidden {
		t.Fatalf("without Alex's identity: %d %s", rec.Code, rec.Body)
	}
	e.identity = true
	for body, code := range map[string]int{`{}`: 400, `not json`: 400, moveRef("acme/none"): 404} {
		if rec := do(t, e.h, "POST", cancel, body); rec.Code != code {
			t.Fatalf("cancel %s: %d %s, want %d", body, rec.Code, rec.Body, code)
		}
	}
	e.passkey = false // no passkey needed: it only removes a waiting move
	if rec := do(t, e.h, "POST", cancel, moveRef("LABS/labs")); rec.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	if evs := e.eventsOf(t, "home_move_cancelled"); len(evs) != 1 || !strings.Contains(evs[0], "labs/labs") || !strings.Contains(evs[0], "owner@example.com") {
		t.Fatalf("audit = %v", evs)
	}
	rec = do(t, e.h, "GET", "/api/projects/pending-moves", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Moves) != 1 {
		t.Fatalf("after cancel: %+v %v", list, err)
	}
	// Server role only.
	e.s.Cfg.Role = config.RoleLocal
	e.h = e.s.Handler()
	for _, r := range []*httptest.ResponseRecorder{do(t, e.h, "GET", "/api/projects/pending-moves", ""), do(t, e.h, "POST", cancel, moveRef("exampleorg/lead-engine"))} {
		if r.Code != http.StatusConflict {
			t.Fatalf("local role: %d %s", r.Code, r.Body)
		}
	}
}

// A move the server is cloning right now is listed as such and cannot be cancelled: 409 with the reason.
func TestCancelPendingMoveRefusedWhileCloning(t *testing.T) {
	e, _ := newAdoptEnv(t)
	now := e.s.now().Unix()
	if _, err := e.s.DB.Exec(`INSERT INTO home_moves (key, device, local_id, created, cloning_at) VALUES ('exampleorg/lead-engine', 'd-mac', 'mac-pl', ?, ?)`, now-30, now-5); err != nil {
		t.Fatal(err)
	}
	var list struct {
		Moves []gitsync.PendingMove `json:"moves"`
	}
	if err := json.Unmarshal(do(t, e.h, "GET", "/api/projects/pending-moves", "").Body.Bytes(), &list); err != nil || len(list.Moves) != 1 || !list.Moves[0].Cloning {
		t.Fatalf("list = %+v %v", list, err)
	}
	rec := do(t, e.h, "POST", "/api/projects/pending-moves/cancel", moveRef("exampleorg/lead-engine"))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "cloning it now") {
		t.Fatalf("cancel while cloning: %d %s", rec.Code, rec.Body)
	}
	var n int
	_ = e.s.DB.QueryRow(`SELECT COUNT(*) FROM home_moves`).Scan(&n)
	if n != 1 || len(e.eventsOf(t, "home_move_cancelled")) != 0 {
		t.Fatalf("the move was removed or audited as cancelled (%d rows)", n)
	}
}
