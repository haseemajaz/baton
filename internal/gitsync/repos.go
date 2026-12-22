package gitsync

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"baton/internal/projects"
	"baton/internal/state"
)

// Repos is the server side of a home move (satellite.RepoEnsurer): it
// creates or finds the Forgejo repo, clones it into repos_dir over SSH and
// registers the clone as a tracked, server-homed project.
type Repos struct {
	// Forgejo returns the API client with the token read at call time, so
	// setting the forgejo connector's secret needs no restart.
	Forgejo func() (Forgejo, error)
	Syncer  *Syncer
	// WorkNames lists names of work projects the server cannot see in its
	// own projects table (the Mac's, as the satellite reports them); Adopt
	// refuses a repo with one of those names. nil = none known.
	WorkNames func() ([]string, error)

	adoptMu sync.Mutex // one adoption at a time
}

// EnsureRepo creates the repo <forgejo_owner>/<name> if needed and returns
// its SSH URL (never one with credentials).
func (r *Repos) EnsureRepo(name string) (string, error) {
	f, err := r.Forgejo()
	if err != nil {
		return "", fmt.Errorf("forgejo: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), HTTPTimeout)
	defer cancel()
	return f.EnsureRepo(ctx, name)
}

// AdoptRepo returns the SSH URL and Forgejo's own spelling of the name of the
// existing repo owner/name in an adopt org; it creates nothing. The caller has
// checked that owner is allow-listed.
func (r *Repos) AdoptRepo(owner, name string) (cloneURL, canonicalName string, err error) {
	f, err := r.Forgejo()
	if err != nil {
		return "", "", fmt.Errorf("forgejo: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), HTTPTimeout)
	defer cancel()
	info, err := f.AdoptRepo(ctx, owner, name)
	if err != nil {
		return "", "", err
	}
	return info.SSHURL, info.Name, nil
}

// DefaultBranch is the default branch Forgejo reports for owner/name: the base
// branch of an adopted repo (satellite.BaseBrancher).
func (r *Repos) DefaultBranch(ctx context.Context, owner, name string) (string, error) {
	f, err := r.Forgejo()
	if err != nil {
		return "", fmt.Errorf("forgejo: %w", err)
	}
	info, err := f.GetRepo(ctx, owner, name)
	if err != nil {
		return "", err
	}
	if err := ValidBaseBranch(info.DefaultBranch); err != nil {
		return "", fmt.Errorf("forgejo: default branch of %s/%s: %w", owner, name, err)
	}
	return info.DefaultBranch, nil
}

// ProtectionWarnings checks, after a home move, that the default branch of
// owner/name is protected and returns what the owner has to do when it is not
// (or when Baton could not tell). The bot has Write, not admin, so it can
// neither set nor read the rule itself; see Forgejo.DefaultBranchProtected.
// nil means protected. It never fails the move: a warning is the result.
func (r *Repos) ProtectionWarnings(ctx context.Context, owner, name string) []string {
	f, err := r.Forgejo()
	if err != nil {
		return []string{fmt.Sprintf("%s/%s: could not check branch protection (%v); %s", owner, name, err, protectionSteps(Forgejo{}, owner, name, "main"))}
	}
	branch, protected, err := f.DefaultBranchProtected(ctx, owner, name)
	switch {
	case err != nil:
		if branch == "" {
			branch = "main"
		}
		return []string{fmt.Sprintf("%s/%s: could not check whether %s is protected (%v); %s", owner, name, branch, err, protectionSteps(f, owner, name, branch))}
	case !protected:
		return []string{fmt.Sprintf("%s/%s: branch %s is not protected, so a leaked agent credential could rewrite or delete it. Baton's Forgejo bot has no admin rights and cannot set this. %s", owner, name, branch, protectionSteps(f, owner, name, branch))}
	}
	return nil
}

// RecordProtection stores the result of a protection check for a server-homed
// project: no warnings means protected (protection_checked is the unix time).
func RecordProtection(db *state.DB, projectID string, now time.Time, warnings []string) error {
	if _, err := db.Exec(`UPDATE project_home SET protection_checked = ?, protection_note = ? WHERE project_id = ?`,
		now.Unix(), strings.Join(warnings, "\n"), projectID); err != nil {
		return fmt.Errorf("record protection of %s: %w", projectID, err)
	}
	return nil
}

func protectionSteps(f Forgejo, owner, name, branch string) string {
	where := "Forgejo, repo " + owner + "/" + name
	if f.URL != "" {
		where = strings.TrimRight(f.URL, "/") + "/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/settings/branches"
	}
	return "Do this by hand in " + where + ": Settings > Branches > add a rule for " + branch + " and turn off force push and deletion."
}

// CloneProject clones cloneURL into RepoDirFor(owner, name) (an existing
// clone of the same URL is kept) and registers the project: tracked, home
// server, forgejo_repo <owner>/<name>, dispatch held. The hold keeps its
// Ready @agent items from running on the VM until the owner allows agents in the
// browser: a home move is a device-token request. It returns the project id.
//
// The project is named after the repo; when another project already has
// that name (the same repo name in two orgs) it is named <owner>-<name>.
//
// The base branch is main for a repo of the create owner (Baton made it, or
// the Mac pushed main to it) and the repo's default branch, as Forgejo reports
// it now, for an adopted repo of another org: the clone starts on it and
// project_home.base_branch records it.
func (r *Repos) CloneProject(ctx context.Context, owner, name, cloneURL string) (string, error) {
	base := DefaultBase
	if !strings.EqualFold(owner, r.Syncer.Cfg.Server.ForgejoOwner) {
		f, err := r.Forgejo()
		if err != nil {
			return "", fmt.Errorf("forgejo: %w", err)
		}
		info, err := f.GetRepo(ctx, owner, name)
		if err != nil {
			return "", err
		}
		if base = info.DefaultBranch; base == "" {
			return "", fmt.Errorf("gitsync: forgejo reports no default branch for %s/%s", owner, name)
		}
	}
	return r.CloneProjectBase(ctx, owner, name, cloneURL, base)
}

// CloneProjectBase is CloneProject with the base branch chosen by the caller.
func (r *Repos) CloneProjectBase(ctx context.Context, owner, name, cloneURL, base string) (string, error) {
	p := r.projectFor(owner, name)
	if err := r.Syncer.CloneBase(ctx, p, cloneURL, base); err != nil {
		return "", err
	}
	if err := r.registerClone(p, owner, name, cloneURL, base); err != nil {
		return "", err
	}
	return p.ID, nil
}

// projectFor is the project a clone of owner/name becomes: it lives in
// RepoDirFor and is named after the repo (owner-name when that name is taken).
func (r *Repos) projectFor(owner, name string) projects.Project {
	s := r.Syncer
	dir := s.RepoDirFor(owner, name)
	pname := name
	var clash int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM projects WHERE name = ? COLLATE NOCASE AND path != ?`, name, dir).Scan(&clash); err == nil && clash > 0 {
		pname = owner + "-" + name
	}
	return projects.Project{ID: projects.ID(dir), Path: dir, Name: pname, Profile: profileFor(s, dir),
		Git: true, Remote: true, Track: projects.TrackTracked}
}

// registerClone records the cloned project: tracked, home server, forgejo_repo
// owner/name, dispatch held, base branch base. From here the sync loop and the
// dispatcher see it, so callers finish setting the clone up first.
func (r *Repos) registerClone(p projects.Project, owner, name, cloneURL, base string) error {
	s := r.Syncer
	// Never turns a stored work project into a non-work one (an unchanged root says "private" for a folder
	// that was a work project): projects.SetProfile is the deliberate way.
	if _, _, err := projects.SyncGuarded(s.DB, []projects.Project{p}, s.Cfg.IsWork); err != nil {
		return fmt.Errorf("gitsync: register %s: %w", name, err)
	}
	if err := projects.SetTrack(s.DB, p.ID, projects.TrackTracked); err != nil {
		return fmt.Errorf("gitsync: register %s: %w", name, err)
	}
	// A project already homed here keeps the base branch it has (a repeated call must not move it).
	if _, err := s.DB.Exec(`INSERT INTO project_home (project_id, home, forgejo_repo, clone_url, synced_at, dispatch_hold, base_branch) VALUES (?, 'server', ?, ?, ?, 1, ?)
		ON CONFLICT(project_id) DO UPDATE SET forgejo_repo = excluded.forgejo_repo, clone_url = excluded.clone_url, dispatch_hold = 1,
			base_branch = CASE WHEN project_home.home = 'server' THEN project_home.base_branch ELSE excluded.base_branch END,
			home = 'server'`,
		p.ID, owner+"/"+name, cloneURL, s.now().Unix(), base); err != nil {
		return fmt.Errorf("gitsync: register %s: %w", name, err)
	}
	return nil
}

// profileFor is the profile of the configured root that contains dir
// ("private" when none does: server-homed projects are private).
func profileFor(s *Syncer, dir string) string {
	for _, root := range s.Cfg.Roots {
		rel, err := filepath.Rel(root.Path, dir)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && root.Profile != "" {
			return root.Profile
		}
	}
	return "private"
}
