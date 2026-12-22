package web

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/satellite"
)

// fakeHomeServer is the server side of a home move.
type fakeHomeServer struct {
	ensured, cloned int
	info            satellite.HomeInfo
	warnings        []string // the clone answer's warnings
}

func (f *fakeHomeServer) HomeInfo(context.Context) (satellite.HomeInfo, error) {
	info := f.info
	if !slices.Contains(info.Hosts, "forgejo") {
		info.Hosts = append(slices.Clone(info.Hosts), "forgejo") // the host of the clone URLs EnsureHome answers
	}
	return info, nil
}

func (f *fakeHomeServer) EnsureHome(_ context.Context, owner, name, _ string) (satellite.HomeMoveResponse, error) {
	if owner != "" {
		f.ensured++
		return satellite.HomeMoveResponse{Key: owner + "/" + name, CloneURL: "ssh://git@forgejo/" + owner + "/" + name + ".git"}, nil
	}
	f.ensured++
	return satellite.HomeMoveResponse{Key: "baton/" + name, CloneURL: "ssh://git@forgejo/baton/" + name + ".git"}, nil
}

func (f *fakeHomeServer) CloneHome(_ context.Context, key string) (satellite.HomeCloneResponse, error) {
	f.cloned++
	return satellite.HomeCloneResponse{Key: key, ProjectID: "srv-1", Warnings: f.warnings}, nil
}

// fakeGit answers the git and gitleaks calls of a clean repo with main and
// one baton/* branch; dirty makes `git status` report changes.
func fakeGit(gitDir string, dirty *bool) satellite.ExecFunc {
	return fakeGitRemotes(gitDir, dirty, nil)
}

// fakeGitRemotes is fakeGit for a repo that also has the given remotes.
func fakeGitRemotes(gitDir string, dirty *bool, remotes map[string]string) satellite.ExecFunc {
	return func(_ context.Context, _, name string, args ...string) ([]byte, error) {
		if name == "gitleaks" {
			return nil, nil
		}
		switch args[0] {
		case "status":
			if *dirty {
				return []byte(" M x.go\n"), nil
			}
			return nil, nil
		case "rev-parse":
			return []byte(gitDir + "\n"), nil
		case "for-each-ref":
			return []byte("refs/heads/main\nrefs/heads/baton/T-1-x\n"), nil
		case "remote":
			if len(args) == 1 {
				var names []string
				for n := range remotes {
					names = append(names, n)
				}
				return []byte(strings.Join(names, "\n")), nil
			}
			if args[1] == "get-url" {
				if u, ok := remotes[args[2]]; ok {
					return []byte(u), nil
				}
				return []byte("error: no such remote"), errors.New("exit 2")
			}
			return nil, nil
		case "push":
			return nil, nil
		}
		return nil, &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
}

// homeEnv is a satellite with a private git project (beta) and the
// work project alpha from newServer.
func homeEnv(t *testing.T) (*Server, projects.Project, projects.Project, *fakeHomeServer, *bool) {
	t.Helper()
	s, alpha := newServer(t)
	s.Cfg.Role = config.RoleSatellite
	beta := projects.Project{ID: "beta-1", Path: filepath.Join(t.TempDir(), "beta"), Name: "beta", Profile: "private", Git: true, Track: projects.TrackTracked}
	if _, err := projects.Sync(s.DB, []projects.Project{alpha, beta}); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetTrack(s.DB, beta.ID, projects.TrackTracked); err != nil {
		t.Fatal(err)
	}
	srv := &fakeHomeServer{}
	dirty := new(bool)
	s.Mover = &satellite.Mover{Cfg: config.Config{WorkProfileName: "yonder"}, DB: s.DB, Server: srv, Exec: fakeGit(t.TempDir(), dirty)}
	return s, alpha, beta, srv, dirty
}

func TestHomeRoutesServerRoleRefuses(t *testing.T) {
	s, alpha := newServer(t)
	serverRole(t, s)
	h := s.Handler()
	for _, tc := range []struct{ path, body string }{
		{"/api/projects/" + alpha.ID + "/home/preview", `{}`},
		{"/api/projects/" + alpha.ID + "/home/move", `{"confirm":true,"preview":"x"}`},
		{"/api/projects/" + alpha.ID + "/home/upload", `{"on":true}`},
	} {
		rec := do(t, h, "POST", tc.path, tc.body)
		if rec.Code != 409 || !strings.Contains(rec.Body.String(), "baton home") {
			t.Errorf("%s: %d %s, want 409 with the CLI command", tc.path, rec.Code, rec.Body)
		}
	}
}

func TestHomeUploadLocalRole(t *testing.T) {
	s, alpha := newServer(t)
	h := s.Handler()
	if rec := do(t, h, "POST", "/api/projects/"+alpha.ID+"/home/upload", `{}`); rec.Code != 400 {
		t.Fatalf("missing on: %d", rec.Code)
	}
	rec := do(t, h, "POST", "/api/projects/"+alpha.ID+"/home/upload", `{"on":true}`)
	if rec.Code != 200 {
		t.Fatalf("upload on: %d %s", rec.Code, rec.Body)
	}
	if hm, _ := satellite.GetHome(s.DB, alpha.ID); !hm.Upload {
		t.Fatal("upload not stored")
	}
	var ev string
	_ = s.DB.QueryRow(`SELECT text FROM events WHERE kind = 'home' ORDER BY id DESC LIMIT 1`).Scan(&ev)
	if !strings.Contains(ev, "uploads on") {
		t.Fatalf("audit = %q", ev)
	}
	// Local role: no server to move to.
	if rec := do(t, h, "POST", "/api/projects/"+alpha.ID+"/home/preview", `{}`); rec.Code != 409 {
		t.Fatalf("preview in the local role: %d", rec.Code)
	}
	// The local role's project detail is unchanged (no home_actions).
	if rec := do(t, h, "GET", "/api/projects/"+alpha.ID, ""); strings.Contains(rec.Body.String(), "home_actions") {
		t.Fatalf("local detail has home_actions: %s", rec.Body)
	}
	s.Cfg.Role = config.RoleSatellite
	var d struct {
		HomeActions homeActionsJSON `json:"home_actions"`
	}
	rec = do(t, s.Handler(), "GET", "/api/projects/"+alpha.ID, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d.HomeActions.CanMove || !d.HomeActions.CanSetUpload || !d.HomeActions.WorkProfile || !d.HomeActions.Upload || d.HomeActions.MoveNote == "" {
		t.Fatalf("home_actions = %+v", d.HomeActions)
	}
}

func TestHomeMoveSatellite(t *testing.T) {
	s, alpha, beta, srv, dirty := homeEnv(t)
	h := s.Handler()
	// A private project with uploads: the switch is for work projects only.
	if rec := do(t, h, "POST", "/api/projects/"+beta.ID+"/home/upload", `{"on":true}`); rec.Code != 400 {
		t.Fatalf("upload on a private project: %d", rec.Code)
	}
	var d struct {
		HomeActions homeActionsJSON `json:"home_actions"`
	}
	_ = json.Unmarshal(do(t, h, "GET", "/api/projects/"+beta.ID, "").Body.Bytes(), &d)
	if !d.HomeActions.CanMove || d.HomeActions.CanSetUpload || d.HomeActions.MoveCommand != "baton home move beta" {
		t.Fatalf("beta home_actions = %+v", d.HomeActions)
	}
	_ = json.Unmarshal(do(t, h, "GET", "/api/projects/"+alpha.ID, "").Body.Bytes(), &d)
	if d.HomeActions.CanMove || !strings.Contains(d.HomeActions.MoveNote, "work projects") {
		t.Fatalf("alpha home_actions = %+v", d.HomeActions)
	}

	// Preview: what will be pushed, nothing done.
	rec := do(t, h, "POST", "/api/projects/"+beta.ID+"/home/preview", `{}`)
	var pv homePreviewJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &pv); err != nil || rec.Code != 200 {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	if !pv.CanMove || len(pv.Branches) != 1 || pv.Branches[0] != "main" || len(pv.Skipped) != 1 || srv.ensured != 0 || pv.Digest == "" {
		t.Fatalf("preview = %+v (server called %d)", pv, srv.ensured)
	}
	clean := pv.Digest
	moveBody := func(digest string) string { return `{"confirm":true,"preview":"` + digest + `"}` }
	// A dirty tree is refused, in the preview and the move.
	*dirty = true
	rec = do(t, h, "POST", "/api/projects/"+beta.ID+"/home/preview", `{}`)
	_ = json.Unmarshal(rec.Body.Bytes(), &pv)
	if pv.CanMove || len(pv.Refusals) == 0 {
		t.Fatalf("dirty preview = %+v", pv)
	}
	if rec := do(t, h, "POST", "/api/projects/"+beta.ID+"/home/move", moveBody(pv.Digest)); rec.Code != 409 || srv.ensured != 0 {
		t.Fatalf("dirty move: %d %s", rec.Code, rec.Body)
	}
	// The clean preview the owner saw no longer holds: refused, with the new preview.
	if rec := do(t, h, "POST", "/api/projects/"+beta.ID+"/home/move", moveBody(clean)); rec.Code != 409 || srv.ensured != 0 ||
		!strings.Contains(rec.Body.String(), "changed since the preview") || !strings.Contains(rec.Body.String(), `"refusals"`) {
		t.Fatalf("stale preview move: %d %s", rec.Code, rec.Body)
	}
	*dirty = false
	// No confirm, no move.
	for _, body := range []string{`{}`, `{"confirm":false}`, `{"confirm":true}`, `not json`} {
		if rec := do(t, h, "POST", "/api/projects/"+beta.ID+"/home/move", body); rec.Code != 400 {
			t.Fatalf("move %s: %d", body, rec.Code)
		}
	}
	srv.warnings = []string{"baton/beta: branch main is not protected. Do this by hand: Settings > Branches"}
	rec = do(t, h, "POST", "/api/projects/"+beta.ID+"/home/move", moveBody(clean))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"key":"baton/beta"`) {
		t.Fatalf("move: %d %s", rec.Code, rec.Body)
	}
	var moved struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &moved); err != nil || len(moved.Warnings) != 1 || !strings.Contains(moved.Warnings[0], "main is not protected") {
		t.Fatalf("move warnings = %v (%v): %s", moved.Warnings, err, rec.Body)
	}
	if hm, _ := satellite.GetHome(s.DB, beta.ID); hm.Home != satellite.HomeServer || srv.cloned != 1 {
		t.Fatalf("home after move = %+v, cloned %d", hm, srv.cloned)
	}
	var ev string
	_ = s.DB.QueryRow(`SELECT text FROM events WHERE kind = 'home' ORDER BY id DESC LIMIT 1`).Scan(&ev)
	if !strings.Contains(ev, "beta moved to the server as baton/beta") || !strings.Contains(ev, "main is not protected") {
		t.Fatalf("audit = %q", ev)
	}
	// Moved: the button is gone and a second move is refused.
	_ = json.Unmarshal(do(t, h, "GET", "/api/projects/"+beta.ID, "").Body.Bytes(), &d)
	if d.HomeActions.CanMove {
		t.Fatalf("moved project still offers a move: %+v", d.HomeActions)
	}
	if rec := do(t, h, "POST", "/api/projects/"+beta.ID+"/home/move", moveBody(clean)); rec.Code != 409 {
		t.Fatalf("second move: %d %s", rec.Code, rec.Body)
	}
}

// A project whose origin is a repo of an adopt org on the server's Forgejo
// shows "adopt" in the preview, with the new repo as the other choice; the
// confirmed move uses the choice the preview was made with.
func TestHomeMoveAdoptsFromOrigin(t *testing.T) {
	s, _, beta, srv, _ := homeEnv(t)
	srv.info = satellite.HomeInfo{Hosts: []string{"git.example.com"}, Owner: "baton", AdoptOwners: []string{"home"}}
	s.Mover = &satellite.Mover{Cfg: config.Config{WorkProfileName: "yonder"}, DB: s.DB, Server: srv, Exec: fakeGitRemotes(t.TempDir(), new(bool),
		map[string]string{"origin": "git@git.example.com:home/beta-repo.git", "mirror": "git@github.com:me/beta.git"})}
	h := s.Handler()
	preview := func(body string) homePreviewJSON {
		t.Helper()
		var pv homePreviewJSON
		rec := do(t, h, "POST", "/api/projects/"+beta.ID+"/home/preview", body)
		if err := json.Unmarshal(rec.Body.Bytes(), &pv); err != nil || rec.Code != 200 {
			t.Fatalf("preview: %d %s", rec.Code, rec.Body)
		}
		return pv
	}
	adopt := preview(`{}`)
	if !adopt.Adopt || adopt.Target != "home/beta-repo" || adopt.AdoptFrom != "origin" || !adopt.CanCreate || !adopt.CanMove {
		t.Fatalf("adopt preview = %+v", adopt)
	}
	create := preview(`{"create":true}`)
	if create.Adopt || create.CanCreate || create.Digest == adopt.Digest {
		t.Fatalf("create preview = %+v", create)
	}
	// A digest from the adopt preview does not confirm a create move (and the reverse).
	rec := do(t, h, "POST", "/api/projects/"+beta.ID+"/home/move", `{"confirm":true,"create":true,"preview":"`+adopt.Digest+`"}`)
	if rec.Code != 409 || srv.ensured != 0 {
		t.Fatalf("mismatched choice: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, h, "POST", "/api/projects/"+beta.ID+"/home/move", `{"confirm":true,"preview":"`+adopt.Digest+`"}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"key":"home/beta-repo"`) {
		t.Fatalf("adopt move: %d %s", rec.Code, rec.Body)
	}
	if hm, _ := satellite.GetHome(s.DB, beta.ID); hm.ForgejoRepo != "home/beta-repo" {
		t.Fatalf("home = %+v", hm)
	}
	var d map[string]any
	_ = json.Unmarshal(do(t, h, "GET", "/api/projects/"+beta.ID, "").Body.Bytes(), &d)
	if d["repo"] != "home/beta-repo" {
		t.Fatalf("project detail repo = %v, want home/beta-repo", d["repo"])
	}
}
