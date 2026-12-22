package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"baton/internal/alerts"
	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/gitident"
	"baton/internal/projects"
	"baton/internal/safego"
	"baton/internal/satellite"
)

// An installation set up before the work profile name, the roots and the other personal settings became
// configurable ran on built-in defaults that are gone or different now. Baton refuses to start on its
// old database until the config names the work profile (openEnv: guessing which projects are work and
// guessing wrong would show them to Telegram), and warns about the rest, loudly and without ever
// changing data on its own: log, `baton doctor` and, in the server role, an ops alert; a Mac tells the
// server the names of its problems. Alerts go to the notifier (Telegram), so their text is generic and
// never names a profile, a term or a path; the details are in the log and in `baton doctor`.
const (
	findingWorkProfile = "upgrade-work-profile"
	findingRoots       = "upgrade-roots"
	findingVault       = "upgrade-vault"
	findingLocks       = "upgrade-lock-dir"
	findingOwner       = "upgrade-owner-handle"
	findingNameRules   = "upgrade-name-rules"
	findingProfiles    = "upgrade-profile-kept"
	findingBatonRepo   = "upgrade-baton-repo"
)

// upgradeFinding is one thing the owner should fix in config.toml.
type upgradeFinding struct {
	Name    string
	Message string // for the log and `baton doctor`
	Alert   string // generic text for the notifier and the health strip
}

var allFindingNames = []string{findingWorkProfile, findingRoots, findingVault, findingLocks, findingOwner, findingNameRules, findingProfiles, findingBatonRepo}

// maxSuggested bounds the [[roots]] lines a message suggests.
const maxSuggested = 4

// upgradeRequired is the error openEnv returns when the database predates work_profile_name and the
// config does not set it.
func upgradeRequired(cause *satellite.UpgradeRequiredError) error {
	return fmt.Errorf("%w: refusing to start. Set work_profile_name in %s first, with the other keys an older installation relied on "+
		"(restricted_terms, owner_handle, [[roots]], vault_path, vault_name, brain_lock_dir, baton_repo, excludes, [dispatch] time_zone, "+
		"[[audit.identity]], [[git.name_rule]]). The exact lines are in docs/upgrade-0.x.md; apply them before installing this version",
		cause, config.DefaultPath())
}

func genericAlert(what string) string {
	return what + "; run baton doctor on the machine for details"
}

// upgradeFindings is what is wrong with the configuration against the data already stored. An error
// means a check could not run: callers then neither raise nor clear alerts.
func upgradeFindings(e *env) ([]upgradeFinding, error) {
	var out []upgradeFinding
	var errs []error
	explicit := strings.TrimSpace(e.cfg.WorkProfileName) != ""
	if err := satellite.CheckWorkProfile(e.db, explicit); err != nil {
		out = append(out, upgradeFinding{findingWorkProfile, err.Error() + "; baton refuses to start until work_profile_name is set (docs/upgrade-0.x.md)",
			genericAlert("the work profile is not configured")})
	}
	if outside, err := projects.OutsideRoots(e.db, e.cfg.Roots); err != nil {
		errs = append(errs, err)
	} else if len(outside) > 0 {
		sugg := projects.SuggestRoots(outside)
		lines := make([]string, 0, maxSuggested)
		for i, r := range sugg {
			if i == maxSuggested {
				lines = append(lines, fmt.Sprintf("... and %d more folders", len(sugg)-maxSuggested))
				break
			}
			lines = append(lines, fmt.Sprintf("[[roots]] path = %q profile = %q", r.Path, r.Profile))
		}
		out = append(out, upgradeFinding{findingRoots, fmt.Sprintf(
			"%d tracked project(s) are outside the configured [[roots]]; they are kept as they are (not untracked, nothing withdrawn, but not rescanned either). Add to config.toml: %s",
			len(outside), strings.Join(lines, "; ")),
			genericAlert(fmt.Sprintf("%d tracked project(s) are outside the configured roots", len(outside)))})
	}
	if found, err := projects.Discover(e.cfg); err != nil {
		errs = append(errs, err)
	} else if kept, err := projects.ProfileConflicts(e.db, found, e.cfg.IsWork); err != nil {
		errs = append(errs, err)
	} else if len(kept) > 0 {
		names := make([]string, len(kept))
		for i, k := range kept {
			names[i] = fmt.Sprintf("%s (stored %s, root says %s)", k.Name, k.Stored, k.Found)
		}
		out = append(out, upgradeFinding{findingProfiles, fmt.Sprintf(
			"%d project(s) keep their work profile although their root now says otherwise: %s. Fix the [[roots]] profile, or change the project on purpose with: baton profile <project> <profile> --yes",
			len(kept), strings.Join(names, ", ")), genericAlert(fmt.Sprintf("%d project(s) kept their work profile although their root says otherwise", len(kept)))})
	}
	if e.cfg.Role != config.RoleLocal && e.cfg.Role != "" {
		if fi, err := os.Stat(e.cfg.VaultPath); err != nil || !fi.IsDir() {
			out = append(out, upgradeFinding{findingVault, fmt.Sprintf("the vault %s does not exist on this %s (vault_path is %s); brain notes are not read or written until it does",
				e.cfg.VaultPath, e.cfg.Role, map[bool]string{true: "set", false: "the built-in default"}[e.cfg.VaultPathSet]),
				genericAlert("the vault folder is missing")})
		}
	}
	if !e.cfg.BatonRepoSet {
		if fi, err := os.Stat(e.cfg.BatonRepo); err != nil || !fi.IsDir() {
			out = append(out, upgradeFinding{findingBatonRepo, fmt.Sprintf("baton_repo is not set and the default %s is not a folder, so the weekly retro and apply have no Baton checkout to work in: set baton_repo to your checkout (or ignore this if you do not run them)", e.cfg.BatonRepo),
				genericAlert("the Baton checkout folder is not configured")})
		}
	}
	if legacy := filepath.Join(config.Home(), ".cache", "aibrain", "locks"); !e.cfg.BrainLockDirSet {
		if fi, err := os.Stat(legacy); err == nil && fi.IsDir() {
			out = append(out, upgradeFinding{findingLocks, fmt.Sprintf("%s exists but brain_lock_dir is not set, so Baton locks in %s and no longer meets the tools that use the older folder: set brain_lock_dir = %q if they still run",
				legacy, e.cfg.BrainLockDir, legacy), genericAlert("the brain lock folder is not configured")})
		}
	}
	if !e.cfg.OwnerHandleSet {
		if handles, err := storedOwners(e); err != nil {
			errs = append(errs, err)
		} else if len(handles) > 0 {
			out = append(out, upgradeFinding{findingOwner, fmt.Sprintf("backlogs carry items owned by @%s but owner_handle is not set: those items are no longer recognised as yours; set owner_handle",
				strings.Join(handles, ", @")), genericAlert("backlog owners do not match the configured owner handle")})
		}
	}
	if names := nameRuleCandidates(e); len(names) > 0 {
		out = append(out, upgradeFinding{findingNameRules, fmt.Sprintf("recent commits in %s were authored under a different name than Baton would use (%s): add [[git.name_rule]] entries if they are meant to keep it",
			strings.Join(names, ", "), "[git] name or the repo's own identity"), genericAlert("commit author names differ from what Baton would use")})
	}
	return out, errors.Join(errs...)
}

// storedOwners lists the handles (other than the agent) that tracked projects' backlogs assign items to.
func storedOwners(e *env) ([]string, error) {
	ps, err := projects.List(e.db, projects.Filter{})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range ps {
		if p.Track != projects.TrackTracked {
			continue
		}
		doc, err := backlog.OpenStore(p.Path).Load()
		if err != nil || doc == nil {
			continue
		}
		for _, it := range doc.Items() {
			o := strings.ToLower(strings.TrimPrefix(it.Owner, "@"))
			if o == "" || o == backlog.OwnerAgent || o == backlog.OwnerWord || seen[o] {
				continue
			}
			seen[o] = true
			out = append(out, o)
		}
	}
	return out, nil
}

// nameRuleCandidates names the tracked repos whose last commits were all made under one author name that
// is not the name Baton would commit under (gitident.Resolve, name rules included): a sign that a
// [[git.name_rule]] the old build had built in is missing. At most maxNameChecks repos are looked at.
func nameRuleCandidates(e *env) []string {
	const maxNameChecks = 30
	ps, err := projects.List(e.db, projects.Filter{})
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var out []string
	checked := 0
	for _, p := range ps {
		if p.Track != projects.TrackTracked || !p.Git || checked >= maxNameChecks {
			continue
		}
		checked++
		id, err := gitident.Resolve(ctx, e.cfg.Git, p.Path)
		if err != nil {
			continue
		}
		cmd := exec.CommandContext(ctx, "git", "-C", p.Path, "log", "-n", "3", "--format=%an")
		b, err := cmd.Output()
		if err != nil {
			continue
		}
		authors := map[string]bool{}
		for _, a := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if a = strings.TrimSpace(a); a != "" {
				authors[a] = true
			}
		}
		if len(authors) != 1 || authors[id.Name] {
			continue
		}
		out = append(out, p.Name)
	}
	return out
}

// upgradeProblemNames are the names of the current findings, what a Mac tells the server.
func upgradeProblemNames(e *env) []string {
	fs, err := upgradeFindings(e)
	if err != nil {
		return nil
	}
	names := make([]string, len(fs))
	for i, f := range fs {
		names[i] = f.Name
	}
	return names
}

// upgradeCache hands the exporter the Mac's setup problems without recomputing them on every export:
// the checks walk every root and every backlog and run git. The list is computed once at start (Warm),
// then again in the background when the config file changed or an hour has passed; Names never waits for
// a computation, so it is safe under the exporter's lock.
type upgradeCache struct {
	compute func() []string
	now     func() time.Time
	mtime   func() time.Time // the config file's modification time
	spawn   func(func())     // starts a refresh off the caller's goroutine
	ttl     time.Duration

	mu    sync.Mutex
	names []string
	at    time.Time
	seen  time.Time
	busy  bool
}

// newUpgradeCache caches upgradeProblemNames(e), refreshing when the config file changes or hourly.
func newUpgradeCache(e *env) *upgradeCache {
	return &upgradeCache{
		compute: func() []string { return upgradeProblemNames(e) },
		now:     time.Now,
		mtime: func() time.Time {
			if fi, err := os.Stat(config.DefaultPath()); err == nil {
				return fi.ModTime()
			}
			return time.Time{}
		},
		spawn: func(f func()) { safego.Go("upgrade checks", f) },
		ttl:   time.Hour,
	}
}

// Warm computes the list once, synchronously (call it before the exporter starts).
func (c *upgradeCache) Warm() { c.store(c.compute()) }

func (c *upgradeCache) store(names []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.names, c.at, c.seen, c.busy = names, c.now(), c.mtime(), false
}

// Names returns the cached list and, when it is stale, starts one background refresh.
func (c *upgradeCache) Names() []string {
	c.mu.Lock()
	names := c.names
	stale := !c.busy && (c.now().Sub(c.at) >= c.ttl || !c.mtime().Equal(c.seen))
	if stale {
		c.busy = true
	}
	c.mu.Unlock()
	if stale {
		c.spawn(func() { c.store(c.compute()) })
	}
	return names
}

// reportUpgradeFindings logs every finding and, when alert is true (the server role), keeps an ops alert
// with the generic text for each: raised once (an alert already there with the same text is not sent
// again) and cleared only when its check ran and found nothing.
func reportUpgradeFindings(e *env, log *slog.Logger, svc alerts.Service, alert bool) {
	findings, ferr := upgradeFindings(e)
	if ferr != nil {
		log.Warn("some upgrade checks could not run", "err", ferr)
	}
	for _, f := range findings {
		log.Warn(f.Message, "check", f.Name)
	}
	if !alert {
		return
	}
	active, err := alerts.Active(e.db)
	if err != nil {
		log.Warn("upgrade alerts not read", "err", err)
		return
	}
	current := map[string]string{}
	for _, a := range active {
		current[a.Name] = a.Message
	}
	raised := map[string]bool{}
	for _, f := range findings {
		raised[f.Name] = true
		if msg, ok := current[f.Name]; ok && msg == f.Alert {
			continue
		}
		if err := svc.Report(f.Name, f.Alert); err != nil {
			log.Warn("upgrade alert not recorded", "err", err)
		}
	}
	if ferr != nil {
		return // a check failed: an alert whose condition may still hold is never cleared
	}
	for _, name := range allFindingNames {
		if raised[name] {
			continue
		}
		if _, err := svc.Resolve(name, "setup problem fixed"); err != nil {
			log.Warn("upgrade alert not cleared", "err", err)
		}
	}
}
