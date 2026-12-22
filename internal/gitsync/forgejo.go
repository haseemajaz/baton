// Package gitsync keeps server-homed project repos in step with Forgejo: it
// creates and clones the repos, runs the sync loop (fetch, fast-forward,
// rebase bookkeeping commits, push), merges BACKLOG.md per item, batches
// backlog bookkeeping commits, and pushes agent branches and main.
//
// Baton pushes only to the remote named "forgejo" and never force-pushes.
package gitsync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// HTTPTimeout bounds one Forgejo API call when the caller's ctx has no deadline.
const HTTPTimeout = 30 * time.Second

// Forgejo is a client for the Forgejo API (repos only). Token is an API
// token read from the credentials dir; it is sent only in the Authorization
// header and never logged or returned in errors.
type Forgejo struct {
	URL, Owner string
	Token      string
	HTTP       *http.Client // nil = http.DefaultClient
}

type repoJSON struct {
	Name          string `json:"name"`
	SSHURL        string `json:"ssh_url"`
	Archived      bool   `json:"archived"`
	DefaultBranch string `json:"default_branch"`
	Empty         bool   `json:"empty"`
	Permissions   struct {
		Admin bool `json:"admin"`
		Push  bool `json:"push"`
	} `json:"permissions"`
}

// RepoInfo is what Baton needs to know about an existing repo before it
// adopts it or archives it.
type RepoInfo struct {
	// Name is the repo name in Forgejo's own spelling (names are
	// case-insensitive there); "" when the answer carried none.
	Name     string
	SSHURL   string // checked: present, no credentials
	Archived bool
	CanPush  bool // the token's user may push (permissions.push)
	CanAdmin bool // the token's user is a repo admin (permissions.admin)
	// DefaultBranch is the branch Forgejo names as the repo's default ("" when
	// the answer carried none). An adopted repo's base branch is this one.
	DefaultBranch string
	// Empty: the repo has no commits at all.
	Empty bool
}

// ErrRepoNotFound is returned by GetRepo for a missing repo (or one the bot
// cannot see: Forgejo answers 404 for both).
var ErrRepoNotFound = errors.New("forgejo: repo not found")

// GetRepo looks up owner/name with the bot token. The owner is explicit: the
// adopted repos live in other organisations than f.Owner. A missing repo is
// ErrRepoNotFound; an SSH URL that is absent or carries credentials is an error.
func (f Forgejo) GetRepo(ctx context.Context, owner, name string) (RepoInfo, error) {
	var r repoJSON
	status, err := f.do(ctx, http.MethodGet, repoPathOf(owner, name), nil, &r)
	switch {
	case err != nil:
		return RepoInfo{}, err
	case status == http.StatusNotFound:
		return RepoInfo{}, fmt.Errorf("%w: %s/%s", ErrRepoNotFound, owner, name)
	case status != http.StatusOK:
		return RepoInfo{}, fmt.Errorf("forgejo: get repo %s/%s: HTTP %d", owner, name, status)
	}
	u, err := f.gitURL(r)
	if err != nil {
		return RepoInfo{}, err
	}
	return RepoInfo{Name: r.Name, SSHURL: u, Archived: r.Archived, CanPush: r.Permissions.Push, CanAdmin: r.Permissions.Admin,
		DefaultBranch: r.DefaultBranch, Empty: r.Empty}, nil
}

// BranchInfo is what the branch object says about one branch.
type BranchInfo struct {
	Exists    bool
	Protected bool
	// CanPush is the token's user may push to the branch (the branch object's
	// user_can_push: false for a protected branch whose rule does not list
	// the bot); PushKnown is false when this Forgejo does not report it.
	CanPush, PushKnown bool
}

// Branch reads the branch object of owner/name (readable with read access).
// A missing branch is Exists false, not an error. It never creates a branch.
func (f Forgejo) Branch(ctx context.Context, owner, name, branch string) (BranchInfo, error) {
	var b struct {
		Protected   bool  `json:"protected"`
		UserCanPush *bool `json:"user_can_push"`
	}
	status, err := f.do(ctx, http.MethodGet, repoPathOf(owner, name)+"/branches/"+escapeBranch(branch), nil, &b)
	switch {
	case err != nil:
		return BranchInfo{}, err
	case status == http.StatusNotFound:
		return BranchInfo{}, nil
	case status != http.StatusOK:
		return BranchInfo{}, fmt.Errorf("forgejo: get branch %s of %s/%s: HTTP %d", branch, owner, name, status)
	}
	out := BranchInfo{Exists: true, Protected: b.Protected}
	if b.UserCanPush != nil {
		out.CanPush, out.PushKnown = *b.UserCanPush, true
	}
	return out, nil
}

// FileExists reports whether path exists on ref (a branch) of owner/name.
func (f Forgejo) FileExists(ctx context.Context, owner, name, path, ref string) (bool, error) {
	segs := strings.Split(path, "/")
	for i, sg := range segs {
		segs[i] = url.PathEscape(sg)
	}
	status, err := f.do(ctx, http.MethodGet, repoPathOf(owner, name)+"/contents/"+strings.Join(segs, "/")+"?ref="+url.QueryEscape(ref), nil, nil)
	switch {
	case err != nil:
		return false, err
	case status == http.StatusOK:
		return true, nil
	case status == http.StatusNotFound:
		return false, nil
	}
	return false, fmt.Errorf("forgejo: get %s of %s/%s: HTTP %d", path, owner, name, status)
}

func escapeBranch(branch string) string {
	segs := strings.Split(branch, "/")
	for i, sg := range segs {
		segs[i] = url.PathEscape(sg)
	}
	return strings.Join(segs, "/")
}

// DefaultBranchProtected reports the repo's default branch and whether a
// branch protection rule covers it. It reads the branch object
// (GET /repos/{owner}/{repo}/branches/{branch}, field "protected"), which
// any user with read access may call. The obvious endpoint,
// .../branch_protections, needs repo admin (Forgejo guards it with reqAdmin),
// which the Baton bot deliberately lacks; so Baton can tell that a rule
// exists but not whether it forbids force push and deletion.
func (f Forgejo) DefaultBranchProtected(ctx context.Context, owner, name string) (branch string, protected bool, err error) {
	var r repoJSON
	status, err := f.do(ctx, http.MethodGet, repoPathOf(owner, name), nil, &r)
	switch {
	case err != nil:
		return "", false, err
	case status != http.StatusOK:
		return "", false, fmt.Errorf("forgejo: get repo %s/%s: HTTP %d", owner, name, status)
	}
	branch = r.DefaultBranch
	if branch == "" {
		branch = "main"
	}
	var b struct {
		Protected bool `json:"protected"`
	}
	status, err = f.do(ctx, http.MethodGet, repoPathOf(owner, name)+"/branches/"+escapeBranch(branch), nil, &b)
	switch {
	case err != nil:
		return branch, false, err
	case status != http.StatusOK:
		return branch, false, fmt.Errorf("forgejo: get branch %s of %s/%s: HTTP %d", branch, owner, name, status)
	}
	return branch, b.Protected, nil
}

// AdoptRepo looks up the existing repo owner/name (any letter case). It
// creates nothing: the repo must exist, must not be archived and the bot must
// be allowed to push to it (permissions.push, a Write team member). The
// returned info carries the SSH URL and Forgejo's own spelling of the name.
func (f Forgejo) AdoptRepo(ctx context.Context, owner, name string) (RepoInfo, error) {
	info, err := f.GetRepo(ctx, owner, name)
	switch {
	case err != nil:
		return RepoInfo{}, err
	case info.Archived:
		return RepoInfo{}, fmt.Errorf("forgejo: %s/%s is archived; unarchive it in Forgejo first", owner, name)
	case !info.CanPush:
		return RepoInfo{}, fmt.Errorf("forgejo: the Baton bot has no push permission on %s/%s; add it to a team with Write", owner, name)
	}
	return info, nil
}

// ArchiveRepo archives owner/name (reversible in Forgejo; nothing is
// deleted). It needs repo admin: a Write team member gets 403.
func (f Forgejo) ArchiveRepo(ctx context.Context, owner, name string) error {
	body, err := json.Marshal(map[string]any{"archived": true})
	if err != nil {
		return fmt.Errorf("forgejo: %w", err)
	}
	status, err := f.do(ctx, http.MethodPatch, repoPathOf(owner, name), body, nil)
	switch {
	case err != nil:
		return err
	case status/100 != 2:
		return fmt.Errorf("forgejo: archive %s/%s: HTTP %d", owner, name, status)
	}
	return nil
}

// EnsureRepo creates the private repo Owner/name if it does not exist and
// returns its SSH clone URL. It is idempotent: an existing repo (409) is
// looked up instead. Owner is tried as an organisation first, then as the
// token's own user.
//
// Git always goes over SSH with the baton user's key (host key pinned in
// known_hosts): the API token is for the API only and never appears in a
// git URL, .git/config or argv. A repo without an SSH URL, or one whose URL
// carries credentials, is refused.
func (f Forgejo) EnsureRepo(ctx context.Context, name string) (cloneURL string, err error) {
	body, err := json.Marshal(map[string]any{"name": name, "private": true, "auto_init": false, "default_branch": "main"})
	if err != nil {
		return "", fmt.Errorf("forgejo: %w", err)
	}
	var r repoJSON
	status, err := f.do(ctx, http.MethodPost, "/api/v1/orgs/"+url.PathEscape(f.Owner)+"/repos", body, &r)
	if err == nil && status == http.StatusNotFound { // Owner is a user, not an org
		status, err = f.do(ctx, http.MethodPost, "/api/v1/user/repos", body, &r)
	}
	switch {
	case err != nil:
		return "", err
	case status == http.StatusCreated:
		return f.gitURL(r)
	case status == http.StatusConflict:
		return f.cloneURL(ctx, name)
	}
	return "", fmt.Errorf("forgejo: create repo %s/%s: HTTP %d", f.Owner, name, status)
}

// RepoExists reports whether Owner/name exists.
func (f Forgejo) RepoExists(ctx context.Context, name string) (bool, error) {
	status, err := f.do(ctx, http.MethodGet, f.repoPath(name), nil, nil)
	switch {
	case err != nil:
		return false, err
	case status == http.StatusOK:
		return true, nil
	case status == http.StatusNotFound:
		return false, nil
	}
	return false, fmt.Errorf("forgejo: get repo %s/%s: HTTP %d", f.Owner, name, status)
}

func (f Forgejo) cloneURL(ctx context.Context, name string) (string, error) {
	var r repoJSON
	status, err := f.do(ctx, http.MethodGet, f.repoPath(name), nil, &r)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("forgejo: get repo %s/%s: HTTP %d", f.Owner, name, status)
	}
	return f.gitURL(r)
}

// gitURL returns the repo's SSH URL, refusing a missing one and any URL that
// carries credentials.
func (f Forgejo) gitURL(r repoJSON) (string, error) {
	u := strings.TrimSpace(r.SSHURL)
	if u == "" {
		return "", errors.New("forgejo: the repo has no ssh_url (enable SSH in Forgejo); Baton clones and pushes over SSH only")
	}
	if strings.HasPrefix(u, "-") || strings.Contains(u, "::") {
		return "", errors.New("forgejo: refusing a clone URL that git would read as an option or a command transport")
	}
	if (f.Token != "" && strings.Contains(u, f.Token)) || hasPassword(u) {
		return "", errors.New("forgejo: refusing a clone URL that carries credentials")
	}
	return u, nil
}

// hasPassword reports whether a URL has a user:password part. scp-style
// git@host:path has no password.
func hasPassword(raw string) bool {
	if !strings.Contains(raw, "://") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return true // unparseable: do not use it
	}
	_, set := u.User.Password()
	return set
}

func (f Forgejo) repoPath(name string) string { return repoPathOf(f.Owner, name) }

func repoPathOf(owner, name string) string {
	return "/api/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
}

// do sends one request and decodes a 2xx JSON body into out (when not nil).
// Non-2xx statuses are returned without an error; transport errors are errors.
func (f Forgejo) do(ctx context.Context, method, path string, body []byte, out any) (int, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, HTTPTimeout)
		defer cancel()
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(f.URL, "/")+path, rd)
	if err != nil {
		return 0, fmt.Errorf("forgejo: %s %s: %w", method, path, err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if f.Token != "" {
		req.Header.Set("Authorization", "token "+f.Token)
	}
	client := f.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err // the URL carries no secret, but keep errors short
		}
		return 0, fmt.Errorf("forgejo: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 == 2 && out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
			return resp.StatusCode, fmt.Errorf("forgejo: %s %s: decode: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}
