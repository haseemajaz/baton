package gitsync

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeForgejo serves the repo endpoints for one org ("baton") and one user
// ("owner"), keeping repos in memory.
type fakeForgejo struct {
	mu    sync.Mutex
	repos map[string]bool // "owner/name"
	calls []string
	ssh   func(key string) string // ssh_url for a repo; nil = ssh://git@git.example.invalid:2222/<key>.git
	// archived and readOnly mark repos ("owner/name") the bot sees archived or
	// cannot push to; admin lists repos it administers (permissions.admin).
	archived, readOnly, admin map[string]bool
	// protected lists repos ("owner/name") whose default branch has a
	// protection rule; defBranch overrides the default branch name ("main");
	// branchStatus, when set, is the answer of the branch endpoint.
	protected    map[string]bool
	defBranch    map[string]string
	branchStatus int
	// T-49: noPush lists repos whose default branch the bot may not push to
	// (user_can_push false); noBranch repos whose default branch does not
	// exist; empty repos without commits; files "owner/name:path" that exist
	// on the default branch (the contents endpoint).
	noPush, noBranch, empty, files map[string]bool
}

func (f *fakeForgejo) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			f.calls = append(f.calls, r.Method+" "+r.URL.Path)
			f.mu.Unlock()
			if r.Header.Get("Authorization") != "token s3cret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}
	create := func(owner string, w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name          string `json:"name"`
			Private       bool   `json:"private"`
			DefaultBranch string `json:"default_branch"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" || !body.Private || body.DefaultBranch != "main" {
			t.Errorf("create body = %+v %v", body, err)
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		key := owner + "/" + body.Name
		if f.repos[key] {
			w.WriteHeader(http.StatusConflict)
			return
		}
		f.repos[key] = true
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(f.repoJSON(key))
	}
	mux.HandleFunc("POST /api/v1/orgs/{owner}/repos", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("owner") != "baton" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		create("baton", w, r)
	}))
	mux.HandleFunc("POST /api/v1/user/repos", auth(func(w http.ResponseWriter, r *http.Request) { create("owner", w, r) }))
	mux.HandleFunc("GET /api/v1/repos/{owner}/{name}", auth(func(w http.ResponseWriter, r *http.Request) {
		// Forgejo finds a repo whatever the letter case and answers with its own spelling.
		key, ok := "", false
		f.mu.Lock()
		for k, v := range f.repos {
			if v && strings.EqualFold(k, r.PathValue("owner")+"/"+r.PathValue("name")) {
				key, ok = k, true
			}
		}
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(f.repoJSON(key))
	}))
	// Like Forgejo: the branch object (readable with read access) says whether
	// the branch is protected; the protection rules themselves need repo admin.
	mux.HandleFunc("GET /api/v1/repos/{owner}/{name}/branches/{branch...}", auth(func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("owner") + "/" + r.PathValue("name")
		f.mu.Lock()
		defer f.mu.Unlock()
		want := "main"
		if b := f.defBranch[key]; b != "" {
			want = b
		}
		switch {
		case f.branchStatus != 0:
			w.WriteHeader(f.branchStatus)
		case !f.repos[key] || r.PathValue("branch") != want || f.noBranch[key]:
			w.WriteHeader(http.StatusNotFound)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"name": want, "protected": f.protected[key], "user_can_push": !f.noPush[key]})
		}
	}))
	mux.HandleFunc("GET /api/v1/repos/{owner}/{name}/contents/{path...}", auth(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.files[r.PathValue("owner")+"/"+r.PathValue("name")+":"+r.PathValue("path")] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"type": "file"})
	}))
	mux.HandleFunc("GET /api/v1/repos/{owner}/{name}/branch_protections", auth(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden) // the bot is a Write member, not an admin
	}))
	mux.HandleFunc("PATCH /api/v1/repos/{owner}/{name}", auth(func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("owner") + "/" + r.PathValue("name")
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case !f.repos[key]:
			w.WriteHeader(http.StatusNotFound)
		case !f.admin[key]:
			w.WriteHeader(http.StatusForbidden)
		default:
			if f.archived == nil {
				f.archived = map[string]bool{}
			}
			f.archived[key] = true
			_ = json.NewEncoder(w).Encode(f.repoJSON(key))
		}
	}))
	return mux
}

// repoJSON is Forgejo's repo object: an HTTPS clone URL (which would need
// the token) and the SSH URL Baton uses.
func (f *fakeForgejo) repoJSON(key string) map[string]any {
	ssh := "ssh://git@git.example.invalid:2222/" + key + ".git"
	if f.ssh != nil {
		ssh = f.ssh(key)
	}
	_, name, _ := strings.Cut(key, "/")
	def := "main"
	if b := f.defBranch[key]; b != "" {
		def = b
	}
	return map[string]any{"name": name, "default_branch": def, "empty": f.empty[key], "clone_url": "https://git.example.invalid/" + key + ".git", "ssh_url": ssh,
		"archived": f.archived[key], "permissions": map[string]bool{"admin": f.admin[key], "push": !f.readOnly[key], "pull": true}}
}

func TestEnsureRepoIdempotent(t *testing.T) {
	ff := &fakeForgejo{repos: map[string]bool{}}
	srv := httptest.NewServer(ff.handler(t))
	defer srv.Close()
	ctx := context.Background()
	for _, tc := range []struct {
		owner, want string
	}{
		{"baton", "ssh://git@git.example.invalid:2222/baton/alpha.git"},
		{"owner", "ssh://git@git.example.invalid:2222/owner/alpha.git"},
	} {
		f := Forgejo{URL: srv.URL + "/", Owner: tc.owner, Token: "s3cret", HTTP: srv.Client()}
		if ok, err := f.RepoExists(ctx, "alpha"); err != nil || ok {
			t.Fatalf("%s: exists before create = %v %v", tc.owner, ok, err)
		}
		for i := range 2 {
			got, err := f.EnsureRepo(ctx, "alpha")
			if err != nil || got != tc.want {
				t.Fatalf("%s: EnsureRepo #%d = %q %v, want %q", tc.owner, i+1, got, err, tc.want)
			}
		}
		if ok, err := f.RepoExists(ctx, "alpha"); err != nil || !ok {
			t.Fatalf("%s: exists after create = %v %v", tc.owner, ok, err)
		}
	}
	bad := Forgejo{URL: srv.URL, Owner: "baton", Token: "wrong", HTTP: srv.Client()}
	if _, err := bad.EnsureRepo(ctx, "beta"); err == nil {
		t.Fatal("EnsureRepo with a bad token succeeded")
	}
}

// TestEnsureRepoSSHOnly: Baton clones and pushes over SSH with the baton
// user's key; the API token never ends up in a git URL. A repo without an
// SSH URL, or one whose URL carries credentials, is refused.
func TestEnsureRepoSSHOnly(t *testing.T) {
	for _, tc := range []struct {
		name, ssh, wantErr string
	}{
		{"scp style", "git@git.example.invalid:baton/alpha.git", ""},
		{"no ssh url", "", "ssh_url"},
		{"url that is an option", "--upload-pack=evil", "option"},
		{"command transport", "ext::sh -c evil", "option"},
		{"token in url", "ssh://git:s3cret@git.example.invalid/baton/alpha.git", "credentials"},
		{"password in url", "https://baton:pw@git.example.invalid/baton/alpha.git", "credentials"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := &fakeForgejo{repos: map[string]bool{}, ssh: func(string) string { return tc.ssh }}
			srv := httptest.NewServer(ff.handler(t))
			defer srv.Close()
			f := Forgejo{URL: srv.URL, Owner: "baton", Token: "s3cret", HTTP: srv.Client()}
			got, err := f.EnsureRepo(context.Background(), "alpha")
			switch {
			case tc.wantErr == "" && (err != nil || got != tc.ssh):
				t.Fatalf("EnsureRepo = %q %v, want %q", got, err, tc.ssh)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("EnsureRepo = %q %v, want an error naming %s", got, err, tc.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), "s3cret") {
				t.Fatalf("error leaks the token: %v", err)
			}
		})
	}
}

// TestAdoptRepo: adopting looks an existing repo up and creates nothing; a
// missing or archived repo, one the bot cannot push to and one whose SSH URL
// carries credentials are refused.
func TestAdoptRepo(t *testing.T) {
	const key = "home/helper-bot"
	for _, tc := range []struct {
		name    string
		setup   func(ff *fakeForgejo)
		wantErr string
		notFind bool
	}{
		{"ok", func(*fakeForgejo) {}, "", false},
		{"missing", func(ff *fakeForgejo) { delete(ff.repos, key) }, "not found", true},
		{"archived", func(ff *fakeForgejo) { ff.archived = map[string]bool{key: true} }, "archived", false},
		{"no push permission", func(ff *fakeForgejo) { ff.readOnly = map[string]bool{key: true} }, "no push permission", false},
		{"credentials in the ssh url", func(ff *fakeForgejo) {
			ff.ssh = func(string) string { return "ssh://git:s3cret@git.example.invalid/home/helper-bot.git" }
		}, "credentials", false},
		{"no ssh url", func(ff *fakeForgejo) { ff.ssh = func(string) string { return "" } }, "ssh_url", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := &fakeForgejo{repos: map[string]bool{key: true}}
			tc.setup(ff)
			srv := httptest.NewServer(ff.handler(t))
			defer srv.Close()
			// Owner "baton" is the create owner: the adopted repo's owner is explicit.
			f := Forgejo{URL: srv.URL, Owner: "baton", Token: "s3cret", HTTP: srv.Client()}
			info, err := f.AdoptRepo(context.Background(), "home", "helper-bot")
			got := info.SSHURL
			if tc.wantErr == "" {
				if err != nil || got != "ssh://git@git.example.invalid:2222/home/helper-bot.git" || info.Name != "helper-bot" {
					t.Fatalf("AdoptRepo = %q %v", got, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("AdoptRepo = %q %v, want an error naming %q", got, err, tc.wantErr)
			}
			if tc.notFind != errors.Is(err, ErrRepoNotFound) {
				t.Errorf("errors.Is(ErrRepoNotFound) = %v for %v", !tc.notFind, err)
			}
			if err != nil && strings.Contains(err.Error(), "s3cret") {
				t.Fatalf("error leaks the token: %v", err)
			}
			for _, c := range ff.calls {
				if strings.HasPrefix(c, "POST") || strings.HasPrefix(c, "PATCH") {
					t.Errorf("adopting wrote to Forgejo: %s", c)
				}
			}
		})
	}
}
