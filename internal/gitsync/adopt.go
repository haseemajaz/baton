package gitsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/projects"
)

// Values of AdoptReport.Backlog.
const (
	// BacklogPresent: BACKLOG.md exists on the base branch.
	BacklogPresent = "present"
	// BacklogCreate: it is missing and the bot may push to the base branch, so
	// Baton creates it as the first bookkeeping commit on the base branch.
	BacklogCreate = "create"
	// BacklogLocal: it is missing and the bot may not push to the base branch
	// (a protected default branch), so nothing is created or pushed; the first
	// backlog write makes the file locally and Baton's bookkeeping pushes stay
	// refused until the owner lets the bot push or merges a BACKLOG.md themselves.
	BacklogLocal = "local"
)

// Errors of Adopt.
var (
	// ErrAdoptRefused wraps the refusals of a preview or an adoption.
	ErrAdoptRefused = errors.New("adopt refused")
	// ErrAdoptChanged: the repo no longer matches the preview the owner confirmed.
	ErrAdoptChanged = errors.New("the repo changed since the preview; look at it again")
)

// AdoptRequest asks to home the existing Forgejo repo Repo (<owner>/<name>) on
// this server without a Mac copy.
type AdoptRequest struct {
	Repo string
	// Apply: do it. false is the preview, which reads Forgejo and changes
	// nothing anywhere.
	Apply bool
	// Digest, when set, is the AdoptReport.Digest the owner confirmed; an applying
	// call whose own check differs does nothing (ErrAdoptChanged).
	Digest string
	// Who is named in the audit event ("owner@..." in the browser, "cli" on
	// the server's shell).
	Who string
}

// AdoptReport is what adopting a repo would do (preview) or did (Applied).
type AdoptReport struct {
	// Key is <owner>/<name> in Forgejo's own spelling (the configured spelling
	// of the owner).
	Key   string `json:"key"`
	Owner string `json:"owner"`
	Name  string `json:"name"`
	// Base is the repo's default branch as Forgejo reports it: the clone, every
	// run branch, Merge and the bookkeeping commits use it. Never guessed and
	// never another branch of the repo (an old master line, say).
	Base string `json:"base_branch"`
	// Dir is where the clone goes (or went).
	Dir string `json:"dir"`
	// Backlog is one of BacklogPresent, BacklogCreate, BacklogLocal.
	Backlog string `json:"backlog"`
	// Protected: a protection rule covers the base branch. BotCanPush: the bot
	// may push to it (PushKnown false: this Forgejo does not say).
	Protected  bool `json:"protected"`
	BotCanPush bool `json:"bot_can_push"`
	PushKnown  bool `json:"push_known"`
	// Steps say what Apply does, in order; Refusals why it cannot; Warnings what
	// The owner must do by hand or know afterwards.
	Steps    []string `json:"steps"`
	Refusals []string `json:"refusals"`
	Warnings []string `json:"warnings"`
	// Digest identifies this preview (repo, base branch, backlog plan, push
	// right and clone URL).
	Digest    string `json:"digest"`
	Applied   bool   `json:"applied"`
	ProjectID string `json:"project_id,omitempty"`

	cloneURL string
	// stale is a pending home move of this repo older than PendingMoveTTL that
	// applying replaces (and audits); a fresh one is a refusal.
	stale *PendingMove
}

// Adopt previews (Apply false) or performs the adoption of an existing
// Forgejo repo that has no Mac copy: it reads the repo's default branch from
// the Forgejo API, checks that the bot can write, refuses work projects
// (names mentioning the work profile or a restricted term, or the name of a
// project the server or the Mac reports with the work profile) and a repo that is homed already, clones
// the default branch over SSH, registers the project with its agents held and
// records the base branch. It never creates, renames or deletes a branch or a
// repo upstream.
//
// BACKLOG.md: when the base branch has none, Baton creates it as its first
// bookkeeping commit on the base branch and pushes it (fast-forward, never
// forced) when the bot may push there. When the branch is protected against
// the bot's pushes (the branch object's user_can_push is false) it pushes
// nothing; the preview and the result say so. Should the push be refused at
// the end anyway, Baton drops its own commit, keeps the file out of git and
// reports the same.
//
// The owner must be server.forgejo_owner or one of forgejo_adopt_owners (the
// allow-list the device-token adoption uses too).
func (r *Repos) Adopt(ctx context.Context, req AdoptRequest) (AdoptReport, error) {
	r.adoptMu.Lock()
	defer r.adoptMu.Unlock()
	rep, err := r.inspectAdopt(ctx, req.Repo)
	if err != nil {
		return rep, err
	}
	who := req.Who
	if who == "" {
		who = "cli"
	}
	if len(rep.Refusals) > 0 {
		if req.Apply {
			_ = events.Record(r.Syncer.DB, "home_adopt", "", fmt.Sprintf("adopting %s refused for %s: %s", cut(req.Repo, 80), who, cut(strings.Join(rep.Refusals, "; "), 300)))
		}
		return rep, fmt.Errorf("%w: %s", ErrAdoptRefused, strings.Join(rep.Refusals, "; "))
	}
	if !req.Apply {
		return rep, nil
	}
	if req.Digest != "" && req.Digest != rep.Digest {
		return rep, ErrAdoptChanged
	}
	if err := r.applyAdopt(ctx, &rep, who); err != nil {
		_ = events.Record(r.Syncer.DB, "home_adopt", "", fmt.Sprintf("adopting %s for %s failed: %s", rep.Key, who, cut(err.Error(), 300)))
		return rep, err
	}
	return rep, nil
}

// inspectAdopt does every read-only check. Refusals are in the report; an
// error is a failure to check at all (Forgejo unreachable).
func (r *Repos) inspectAdopt(ctx context.Context, target string) (AdoptReport, error) {
	var rep AdoptReport
	refuse := func(f string, a ...any) { rep.Refusals = append(rep.Refusals, fmt.Sprintf(f, a...)) }
	s := r.Syncer
	o, n, ok := strings.Cut(strings.TrimSpace(target), "/")
	if !ok || !config.ValidOwnerName(o) || !config.ValidRepoName(n) {
		refuse("%q is not <owner>/<repo name>", cut(target, 80))
		return rep, nil
	}
	owner, ok := s.adoptableOwner(o)
	if !ok {
		refuse("owner %q is not server.forgejo_owner or in server.forgejo_adopt_owners; add the organisation to forgejo_adopt_owners in the server's config.toml (and give the Baton bot Write on the repo) first", o)
		return rep, nil
	}
	rep.Owner, rep.Name, rep.Key = owner, n, owner+"/"+n
	pol := s.Cfg.Policy()
	if pol.Mentions(owner) || pol.Mentions(n) {
		refuse("%s mentions the work profile or a restricted term: work projects stay on the Mac and never go to the server", rep.Key)
		return rep, nil
	}
	if hit, err := r.workProject(n); err != nil {
		refuse("cannot tell whether %s is a work project (%v); nothing was done", rep.Key, err)
		return rep, nil
	} else if hit != "" {
		refuse("%s: a project named %s has the work profile; work projects stay on the Mac and never go to the server", rep.Key, hit)
		return rep, nil
	}
	f, err := r.Forgejo()
	if err != nil {
		return rep, fmt.Errorf("forgejo: %w", err)
	}
	info, err := f.AdoptRepo(ctx, owner, n)
	switch {
	case errors.Is(err, ErrRepoNotFound):
		refuse("%s does not exist in Forgejo, or the Baton bot cannot see it; Baton adopts existing repos only and never creates one here", rep.Key)
		return rep, nil
	case err != nil && (strings.Contains(err.Error(), "archived") || strings.Contains(err.Error(), "push permission")):
		refuse("%s", strings.TrimPrefix(err.Error(), "forgejo: "))
		return rep, nil
	case err != nil:
		return rep, err
	}
	if info.Name != "" { // Forgejo's own spelling is the key
		rep.Name, rep.Key = info.Name, owner+"/"+info.Name
		if pol.Mentions(info.Name) {
			refuse("%s mentions the work profile or a restricted term: work projects stay on the Mac and never go to the server", rep.Key)
			return rep, nil
		}
	}
	rep.cloneURL = info.SSHURL
	rep.Dir = s.RepoDirFor(owner, rep.Name)
	if reason, stale, err := r.homedAlready(rep.Key); err != nil {
		return rep, err
	} else if reason != "" {
		refuse("%s", reason)
		return rep, nil
	} else {
		rep.stale = stale
	}
	rep.Base = info.DefaultBranch
	switch err := ValidBaseBranch(rep.Base); {
	case err != nil:
		refuse("Forgejo's default branch of %s is unusable: %v", rep.Key, err)
	case info.Empty:
		refuse("%s has no commits; push a first commit to %s in Forgejo (Baton never creates a branch upstream)", rep.Key, rep.Base)
	}
	if len(rep.Refusals) > 0 {
		return rep, nil
	}
	br, err := f.Branch(ctx, owner, rep.Name, rep.Base)
	if err != nil {
		return rep, err
	}
	if !br.Exists {
		refuse("Forgejo names %s as the default branch of %s, but it has no such branch; Baton never creates or renames a branch upstream", rep.Base, rep.Key)
		return rep, nil
	}
	rep.Protected, rep.BotCanPush, rep.PushKnown = br.Protected, br.CanPush, br.PushKnown
	has, err := f.FileExists(ctx, owner, rep.Name, "BACKLOG.md", rep.Base)
	if err != nil {
		return rep, err
	}
	switch {
	case has:
		rep.Backlog = BacklogPresent
	case br.PushKnown && !br.CanPush:
		rep.Backlog = BacklogLocal
	default:
		rep.Backlog = BacklogCreate
	}
	rep.Steps = nil
	if rep.stale != nil {
		rep.Steps = append(rep.Steps, fmt.Sprintf("replace the stale home move of %s that device %s announced %s ago and never finished (cancel one yourself with `baton home cancel`)", rep.Key, rep.stale.Device, r.Syncer.now().Sub(rep.stale.Created).Round(time.Minute)))
	}
	rep.Steps = append(rep.Steps,
		fmt.Sprintf("clone %s over SSH on branch %s (its default branch) into %s", rep.Key, rep.Base, rep.Dir),
		fmt.Sprintf("register the project with its agents held; every run branch, Merge and bookkeeping commit uses %s", rep.Base))
	switch rep.Backlog {
	case BacklogPresent:
		rep.Steps = append(rep.Steps, "BACKLOG.md is on "+rep.Base+": nothing to create")
	case BacklogCreate:
		rep.Steps = append(rep.Steps, fmt.Sprintf("BACKLOG.md is missing: create it as the first Baton bookkeeping commit on %s and push it (fast-forward, never forced)", rep.Base))
	case BacklogLocal:
		rep.Steps = append(rep.Steps, fmt.Sprintf("BACKLOG.md is missing and the bot may not push to %s: NOTHING is pushed; the backlog starts local (first backlog write creates the file)", rep.Base))
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("The Baton bot cannot push to %s (a protection rule keeps it out). Baton's bookkeeping commits (backlog changes) and Merges into %s stay local on the VM; the sync shows \"the bot cannot push to %s\" for this project until you add the bot to the rule's push list, or merge a BACKLOG.md into %s yourself. Agent branches (baton/*) push fine, and because they are cut from the local %s they carry that local BACKLOG.md commit, so merging one in Forgejo brings the file in.", rep.Base, rep.Base, rep.Base, rep.Base, rep.Base))
	}
	if !br.Protected {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s is not protected in Forgejo, so a leaked agent credential could rewrite or delete it. The bot is not an admin and cannot set this; add a rule by hand (Settings > Branches).", rep.Base))
	}
	rep.Digest = adoptDigest(rep)
	return rep, nil
}

// adoptableOwner returns the owner in its configured spelling when it is the
// create owner or an adopt owner.
func (s *Syncer) adoptableOwner(o string) (string, bool) {
	if c := s.Cfg.Server.ForgejoOwner; c != "" && strings.EqualFold(o, c) {
		return c, true
	}
	for _, a := range s.Cfg.Server.ForgejoAdoptOwners {
		if strings.EqualFold(o, a) {
			return a, true
		}
	}
	return "", false
}

// workProject returns the name of a project with the work profile (on this
// server, or reported by the Mac) whose name is the repo name ("" = none).
func (r *Repos) workProject(repo string) (string, error) {
	pol := r.Syncer.Cfg.Policy()
	rows, err := r.Syncer.DB.Query(`SELECT name, path, profile FROM projects`)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name, path, profile string
		if err := rows.Scan(&name, &path, &profile); err != nil {
			return "", err
		}
		if !pol.IsWork(profile) {
			continue
		}
		if strings.EqualFold(name, repo) || strings.EqualFold(filepath.Base(path), repo) {
			return name, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if r.WorkNames == nil {
		return "", nil
	}
	names, err := r.WorkNames()
	if err != nil {
		return "", err
	}
	for _, n := range names {
		if strings.EqualFold(n, repo) || strings.EqualFold(filepath.Base(n), repo) {
			return n, nil
		}
	}
	return "", nil
}

// homedAlready returns why key cannot be adopted: it is bound to a project on
// this server, or a home move of it from the Mac is pending and fresh ("" =
// free). A pending move older than PendingMoveTTL died half-way: it is returned
// as stale and applying replaces it.
func (r *Repos) homedAlready(key string) (string, *PendingMove, error) {
	var n int
	if err := r.Syncer.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM project_keys WHERE key = ? COLLATE NOCASE AND project_id != '')
		+ (SELECT COUNT(*) FROM project_home WHERE forgejo_repo = ? COLLATE NOCASE)`, key, key).Scan(&n); err != nil {
		return "", nil, fmt.Errorf("gitsync: check %s: %w", key, err)
	}
	if n > 0 {
		return key + " is already homed on this server; nothing to adopt", nil, nil
	}
	m, found, err := PendingMoveOf(r.Syncer.DB, key, r.Syncer.now())
	switch {
	case err != nil:
		return "", nil, err
	case !found:
		return "", nil, nil
	case m.Cloning:
		// Whatever its age: the server is cloning this repo for the Mac right now.
		return fmt.Sprintf("the server is cloning %s for a home move from the Mac (device %s) right now; try again in a few minutes", key, m.Device), nil, nil
	case m.Stale:
		return "", &m, nil
	}
	return fmt.Sprintf("a home move of %s from the Mac (device %s) is pending, started %s ago; it expires after %s, or cancel it with `baton home cancel %s` (or the Cancel button under Projects)",
		key, m.Device, r.Syncer.now().Sub(m.Created).Round(time.Minute), PendingMoveTTL, m.Key), nil, nil
}

func adoptDigest(r AdoptReport) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%s|%v|%v|%v", r.Key, r.Base, r.Backlog, r.cloneURL, r.Protected, r.BotCanPush, r.PushKnown)))
	return hex.EncodeToString(h[:12])
}

// applyAdopt replaces a stale pending move, clones, settles BACKLOG.md per the
// plan and only then registers the project, so the sync loop and the dispatcher
// never see a half-set-up clone.
func (r *Repos) applyAdopt(ctx context.Context, rep *AdoptReport, who string) error {
	s := r.Syncer
	if rep.stale != nil {
		if err := deleteStaleMove(s.DB, rep.stale.Key, s.now()); err != nil {
			return err
		}
		_ = events.Record(s.DB, "home_move_cancelled", "", fmt.Sprintf("stale pending home move of %s from device %s replaced by the adoption, for %s", rep.stale.Key, rep.stale.Device, who))
	}
	p := r.projectFor(rep.Owner, rep.Name)
	if err := s.CloneBase(ctx, p, rep.cloneURL, rep.Base); err != nil {
		return err
	}
	if rep.Backlog == BacklogCreate {
		if w := r.createBacklog(ctx, rep, p); w != "" {
			rep.Backlog = BacklogLocal
			rep.Warnings = append(rep.Warnings, w)
		}
	}
	if err := r.registerClone(p, rep.Owner, rep.Name, rep.cloneURL, rep.Base); err != nil {
		return err
	}
	rep.ProjectID, rep.Applied = p.ID, true
	_ = events.Record(s.DB, "home_adopt", p.ID, fmt.Sprintf("adopted %s (base branch %s, agents held, BACKLOG.md %s) for %s", rep.Key, rep.Base, rep.Backlog, who))
	if err := RecordProtection(s.DB, p.ID, s.now(), r.ProtectionWarnings(ctx, rep.Owner, rep.Name)); err != nil {
		rep.Warnings = append(rep.Warnings, err.Error())
	}
	return nil
}

// createBacklog writes an empty BACKLOG.md into the fresh clone and commits
// and pushes it as the first bookkeeping commit on the base branch, under the
// BACKLOG.md lock like every bookkeeping commit. It returns "" on success and
// otherwise a warning; then nothing was pushed and the file stays out of git
// (the clone is exactly Forgejo's base branch again).
func (r *Repos) createBacklog(ctx context.Context, rep *AdoptReport, p projects.Project) string {
	s := r.Syncer
	dir := p.Path
	held, release, err := backlog.OpenStore(dir).Hold()
	if err != nil {
		return fmt.Sprintf("BACKLOG.md was not created: %v", err)
	}
	defer release()
	// Never commit anywhere but the base branch.
	if head, err := s.git(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD"); err != nil || head != rep.Base {
		return fmt.Sprintf("BACKLOG.md was not created: the clone is on %q, not on its base branch %s", head, rep.Base)
	}
	start, err := s.git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Sprintf("BACKLOG.md was not created: %v", err)
	}
	if err := held.Update(func(*backlog.Document) error { return nil }); err != nil {
		return fmt.Sprintf("BACKLOG.md was not created: %v", err)
	}
	local := func(why error) string {
		_, _ = s.git(ctx, dir, "reset", "--quiet", "--mixed", start) // our own commit only; the file stays, untracked
		return fmt.Sprintf("BACKLOG.md was created in the clone only: %v. Nothing was pushed; later bookkeeping commits stay local and the sync shows \"the bot cannot push to %s\" until the bot may push there, or you merge a BACKLOG.md into %s yourself.", why, rep.Base, rep.Base)
	}
	if err := s.commitBookkeeping(ctx, dir, []string{"BACKLOG.md"}, "backlog: create BACKLOG.md (baton)"); err != nil {
		return local(err)
	}
	if err := s.push(ctx, dir, rep.Base); err != nil {
		return local(fmt.Errorf("pushing it to %s was refused: %w", rep.Base, err))
	}
	return ""
}
