package satellite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"baton/internal/config"
)

// A project whose git remote already points at the server's Forgejo, in one
// of the orgs the server adopts from, is homed on that repo instead of a new
// baton/<name> duplicate (decision D-5 a). The Mac recognises such a remote
// from what the server tells it (HomeInfo): it never guesses a host and never
// names an owner the server did not list.

// scpRemoteRe is git's scp-like syntax: [user@]host:path.
var scpRemoteRe = regexp.MustCompile(`^(?:[^@/\s]+@)?([^:/\s]+):(.+)$`)

// remoteRepo is the host and the owner/name a git remote URL names.
type remoteRepo struct {
	Host, Owner, Name string
}

// parseRemote reads host, owner and repo name from a remote URL (ssh://,
// https://, scp-like). A URL that is not <host>/<owner>/<name>[.git] (a local
// path, a deeper path, a missing part) is not a repo of a Forgejo owner.
func parseRemote(raw string) (remoteRepo, bool) {
	raw = strings.TrimSpace(raw)
	var host, path string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			return remoteRepo{}, false
		}
		host, path = u.Hostname(), u.Path
	} else if m := scpRemoteRe.FindStringSubmatch(raw); m != nil {
		host, path = m[1], m[2]
	} else {
		return remoteRepo{}, false
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	parts := strings.Split(path, "/")
	if len(parts) != 2 || !config.ValidOwnerName(parts[0]) || !repoNameRe.MatchString(parts[1]) || strings.HasSuffix(parts[1], ".git") {
		return remoteRepo{}, false
	}
	return remoteRepo{Host: strings.ToLower(host), Owner: parts[0], Name: parts[1]}, true
}

// adoptTarget is a repo a project's remote names in an adopt org.
type adoptTarget struct {
	Owner, Name, Remote string // Owner in the server's spelling
}

// findAdoptTarget looks through the project's remotes (name -> URL) for
// repos on the server's Forgejo host in an adopt org. Several remotes naming
// the same repo are one target (the first remote name in sorted order is
// reported); different repos are ambiguous and returned as an error.
func findAdoptTarget(info HomeInfo, remotes map[string]string) (*adoptTarget, error) {
	hosts := make([]string, 0, len(info.Hosts))
	for _, h := range info.Hosts {
		hosts = append(hosts, strings.ToLower(h))
	}
	names := make([]string, 0, len(remotes))
	for n := range remotes {
		names = append(names, n)
	}
	slices.Sort(names)
	var found []adoptTarget
	for _, n := range names {
		r, ok := parseRemote(remotes[n])
		if !ok || !slices.Contains(hosts, r.Host) {
			continue
		}
		i := slices.IndexFunc(info.AdoptOwners, func(o string) bool { return strings.EqualFold(o, r.Owner) })
		if i < 0 {
			continue
		}
		t := adoptTarget{Owner: info.AdoptOwners[i], Name: r.Name, Remote: n}
		if !slices.ContainsFunc(found, func(f adoptTarget) bool {
			return strings.EqualFold(f.Owner, t.Owner) && strings.EqualFold(f.Name, t.Name)
		}) {
			found = append(found, t)
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return &found[0], nil
	}
	var list []string
	for _, f := range found {
		list = append(list, fmt.Sprintf("%s/%s (remote %s)", f.Owner, f.Name, f.Remote))
	}
	return nil, fmt.Errorf("remotes point at several adoptable Forgejo repos: %s; remove the wrong remote or move with --create", strings.Join(list, ", "))
}

// HomeInfo asks the server what it needs to recognise adoptable remotes.
func (c *Client) HomeInfo(ctx context.Context) (HomeInfo, error) {
	var res HomeInfo
	err := c.request(ctx, http.MethodGet, "/api/sat/home/info", nil, &res)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		return HomeInfo{}, nil // a server from before adoption: nothing to adopt
	}
	return res, err
}
