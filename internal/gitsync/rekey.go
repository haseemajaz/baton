package gitsync

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"baton/internal/backlog"
	"baton/internal/config"
	"baton/internal/events"
	"baton/internal/projects"
	"baton/internal/state"
)

// Rekeyer moves a server-homed project from its Forgejo repo to another one
// (typically baton/<x> to an adopted org's existing repo), without touching
// the clone directory: the clone stays where it is, only its forgejo remote,
// the project's key and the Mac's view change. It never forces a push and
// never deletes anything.
type Rekeyer struct {
	DB     *state.DB
	Syncer *Syncer
	// Forgejo returns the API client (token read at call time).
	Forgejo func() (Forgejo, error)
	// AdoptOwners is server.forgejo_adopt_owners; CreateOwner is
	// server.forgejo_owner (the old repos live there).
	AdoptOwners []string
	CreateOwner string
}

// targetRef is where the target repo's branches are fetched to, kept apart
// from every other ref and removed afterwards.
const targetRef = "refs/rekey-target/"

// Relation of the clone's base branch (main, or an adopted repo's default
// branch) to the target's branch of the same name.
const (
	RelEmpty    = "target has no base branch yet" // push creates it
	RelSame     = "base branch is identical"      // nothing to move
	RelPush     = "target base branch is behind"  // fast-forward the target
	RelPull     = "target base branch is ahead"   // fast-forward the clone
	RelDiverged = "base branch has diverged"      // refused
)

// RekeyReport is what a rekey found and, with apply, did.
type RekeyReport struct {
	ProjectID, Name, Path string
	OldKey, NewKey        string
	NewURL                string
	// Base is the project's base branch (project_home.base_branch): the branch
	// the clone is on and compared with the target's branch of that name.
	Base          string
	Relation      string
	Ahead, Behind int      // clone's base branch vs the target's
	Branches      []string // pushed (the base branch and non-baton branches)
	Refusals      []string
	// Archive is "" (old repo not in the create owner), "will" (the bot is
	// admin and will archive it) or the manual step to do in Forgejo.
	Archive string
	Applied bool
}

// Lines renders the report for the CLI.
func (r RekeyReport) Lines() string {
	var b strings.Builder
	fmt.Fprintf(&b, "rekey %s (%s)\n  from %s to %s (base branch %s)\n", r.Name, r.Path, r.OldKey, r.NewKey, r.Base)
	if r.Relation != "" {
		fmt.Fprintf(&b, "  %s (clone ahead %d, behind %d)\n", r.Relation, r.Ahead, r.Behind)
	}
	if len(r.Branches) > 0 {
		fmt.Fprintf(&b, "  push (never forced): %s\n", strings.Join(r.Branches, ", "))
	}
	b.WriteString("  then the forgejo remote of the server clone, the key and the Mac's remote follow; nothing is deleted\n")
	if r.Archive != "" {
		fmt.Fprintf(&b, "  old repo: %s\n", r.Archive)
	}
	for _, x := range r.Refusals {
		fmt.Fprintf(&b, "  REFUSED: %s\n", x)
	}
	return b.String()
}

// ErrRekeyRefused is returned when the report has refusals.
var ErrRekeyRefused = errors.New("rekey refused")

// Rekey inspects the move of project (name, id or current key) to target
// (<owner>/<name> of an adopt org) and, when apply is true and nothing
// refuses it, performs it:
//
//  1. fetch the target repo into refs/rekey-target/*;
//  2. the target's main must be an ancestor of (or equal to) the clone's main
//     (the clone's branches are pushed), or the clone's main an ancestor of
//     the target's (the clone fast-forwards); a diverged main is refused and
//     its divergence reported;
//  3. push main and the non-baton branches, atomically and without force;
//  4. point the clone's forgejo remote at the target;
//  5. in one transaction: project_keys, project_home and the queued
//     commands take the new key; an audit event is recorded;
//  6. archive the old baton repo when the bot is admin there, else report
//     the manual step.
//
// The Mac learns the new key and URL from its next poll (Home.CloneURL).
func (r *Rekeyer) Rekey(ctx context.Context, project, target string, apply bool) (RekeyReport, error) {
	var rep RekeyReport
	refuse := func(f string, a ...any) { rep.Refusals = append(rep.Refusals, fmt.Sprintf(f, a...)) }
	p, oldKey, err := r.resolve(project)
	if err != nil {
		return rep, err
	}
	rep.ProjectID, rep.Name, rep.Path, rep.OldKey = p.ID, p.Name, p.Path, oldKey
	if rep.Base = BaseBranch(r.DB, p.ID); rep.Base == "" {
		rep.Base = DefaultBase
	}
	owner, name, err := r.parseTarget(target)
	if err != nil {
		return rep, err
	}
	rep.NewKey = owner + "/" + name
	if err := r.checkUnbound(oldKey, rep.NewKey, p.Name); err != nil {
		return rep, err
	}
	f, err := r.Forgejo()
	if err != nil {
		return rep, fmt.Errorf("forgejo: %w", err)
	}
	// The same checks as an adoption: exists, not archived, bot may push.
	info, err := f.AdoptRepo(ctx, owner, name)
	if err == nil {
		rep.NewURL = info.SSHURL
		if info.Name != "" { // Forgejo's own spelling is the key
			rep.NewKey = owner + "/" + info.Name
			err = r.checkUnbound(oldKey, rep.NewKey, p.Name)
		}
	}
	if err != nil {
		if errors.Is(err, ErrRekeyRefused) {
			return rep, err
		}
		if errors.Is(err, ErrRepoNotFound) || strings.Contains(err.Error(), "archived") || strings.Contains(err.Error(), "push permission") {
			refuse("%s", strings.TrimPrefix(err.Error(), "forgejo: "))
			return rep, fmt.Errorf("%w: %s", ErrRekeyRefused, strings.Join(rep.Refusals, "; "))
		}
		return rep, err
	}
	if err := r.inspect(ctx, &rep, refuse); err != nil {
		return rep, err
	}
	rep.Archive = r.archivePlan(ctx, f, oldKey)
	if len(rep.Refusals) > 0 {
		return rep, fmt.Errorf("%w: %s", ErrRekeyRefused, strings.Join(rep.Refusals, "; "))
	}
	if !apply {
		return rep, nil
	}
	defer r.dropTargetRefs(ctx, p.Path)
	if err := r.perform(ctx, &rep, p); err != nil {
		return rep, err
	}
	rep.Applied = true
	if strings.HasPrefix(rep.Archive, "will") {
		ao, an, _ := strings.Cut(oldKey, "/")
		if err := f.ArchiveRepo(ctx, ao, an); err != nil {
			rep.Archive = fmt.Sprintf("could not archive it (%v); archive %s in Forgejo by hand: repo > Settings > Archive this repository", err, oldKey)
		} else {
			rep.Archive = "archived " + oldKey + " (reversible in Forgejo; nothing deleted)"
		}
	}
	return rep, nil
}

// checkUnbound refuses a target equal to the current repo or already bound to
// a project (project_keys or project_home), comparing case-insensitively:
// Forgejo treats home/X and home/x as one repo.
func (r *Rekeyer) checkUnbound(oldKey, newKey, name string) error {
	if strings.EqualFold(newKey, oldKey) {
		return fmt.Errorf("%s is already homed on %s", name, oldKey)
	}
	var bound int
	if err := r.DB.QueryRow(`SELECT (SELECT COUNT(*) FROM project_keys WHERE key = ? COLLATE NOCASE)
		+ (SELECT COUNT(*) FROM project_home WHERE forgejo_repo = ? COLLATE NOCASE)`, newKey, newKey).Scan(&bound); err != nil {
		return err
	}
	if bound > 0 {
		return fmt.Errorf("%w: %s is already bound to a project on this server", ErrRekeyRefused, newKey)
	}
	return nil
}

// resolve finds the server-homed project by key, id or name.
func (r *Rekeyer) resolve(project string) (projects.Project, string, error) {
	var id string
	if strings.Contains(project, "/") {
		_ = r.DB.QueryRow(`SELECT project_id FROM project_home WHERE forgejo_repo = ? AND home = 'server'`, project).Scan(&id)
	}
	var p projects.Project
	var err error
	if id != "" {
		p, err = projects.Get(r.DB, id)
	} else {
		p, err = projects.Get(r.DB, project)
	}
	if err != nil {
		return p, "", err
	}
	var key string
	if err := r.DB.QueryRow(`SELECT COALESCE(forgejo_repo, '') FROM project_home WHERE project_id = ? AND home = 'server'`, p.ID).Scan(&key); err != nil || key == "" {
		return p, "", fmt.Errorf("%s is not homed on this server", p.Name)
	}
	return p, key, nil
}

// parseTarget accepts <owner>/<name> with an owner of the adopt list (any
// case, returned in the configured spelling) and a plain repo name.
func (r *Rekeyer) parseTarget(target string) (owner, name string, err error) {
	o, n, ok := strings.Cut(strings.TrimSpace(target), "/")
	if !ok || !config.ValidOwnerName(o) || !config.ValidRepoName(n) {
		return "", "", fmt.Errorf("target %q: want <owner>/<repo name>", target)
	}
	for _, a := range r.AdoptOwners {
		if strings.EqualFold(a, o) {
			return a, n, nil
		}
	}
	return "", "", fmt.Errorf("target owner %q is not in server.forgejo_adopt_owners", o)
}

func (r *Rekeyer) inspect(ctx context.Context, rep *RekeyReport, refuse func(string, ...any)) error {
	s, dir, base := r.Syncer, rep.Path, rep.Base
	if _, err := s.git(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+base); err != nil {
		refuse("the server clone has no %s branch (its base branch)", base)
		return nil
	}
	r.dropTargetRefs(ctx, dir)
	if _, err := s.git(ctx, dir, "fetch", "--quiet", "--no-tags", "--", rep.NewURL, "+refs/heads/*:"+targetRef+"*"); err != nil {
		return fmt.Errorf("fetch %s: %w", rep.NewKey, err)
	}
	refs, err := s.git(ctx, dir, "for-each-ref", "--format=%(refname)", "refs/heads/")
	if err != nil {
		return fmt.Errorf("list branches: %w", err)
	}
	for _, ref := range strings.Fields(refs) {
		if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok && (b == base || !strings.HasPrefix(b, "baton/")) {
			rep.Branches = append(rep.Branches, b)
		}
	}
	for _, b := range rep.Branches {
		t := targetRef + b
		if _, err := s.git(ctx, dir, "rev-parse", "--verify", "--quiet", t); err != nil {
			if b == base {
				rep.Relation = RelEmpty
			}
			continue // the branch is new on the target
		}
		local := "refs/heads/" + b
		switch {
		case r.same(ctx, dir, local, t):
			if b == base {
				rep.Relation = RelSame
			}
		case r.ancestor(ctx, dir, t, local): // target behind: ff push
			if b == base {
				rep.Relation = RelPush
			}
		case r.ancestor(ctx, dir, local, t):
			if b != base {
				refuse("branch %s is behind the target; the clone does not fast-forward side branches", b)
				break
			}
			rep.Relation = RelPull
		default:
			if b == base {
				rep.Relation = RelDiverged
			}
			refuse("%s", r.divergence(ctx, dir, b))
		}
	}
	if out, err := s.git(ctx, dir, "rev-list", "--left-right", "--count", "refs/heads/"+base+"..."+targetRef+base); err == nil {
		fmt.Sscanf(out, "%d\t%d", &rep.Ahead, &rep.Behind) //nolint:errcheck // display only
	}
	if rep.Relation == RelPull {
		if out, err := s.git(ctx, dir, "status", "--porcelain"); err != nil || out != "" {
			refuse("the clone has uncommitted changes; it cannot fast-forward to the target's %s", base)
		}
		if cur, err := s.git(ctx, dir, "symbolic-ref", "--short", "HEAD"); err != nil || cur != base {
			refuse("the clone is not on %s; it cannot fast-forward to the target's %s", base, base)
		}
	}
	return nil
}

func (r *Rekeyer) ancestor(ctx context.Context, dir, a, b string) bool {
	_, err := r.Syncer.git(ctx, dir, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

func (r *Rekeyer) same(ctx context.Context, dir, a, b string) bool {
	x, err1 := r.Syncer.git(ctx, dir, "rev-parse", a)
	y, err2 := r.Syncer.git(ctx, dir, "rev-parse", b)
	return err1 == nil && err2 == nil && x == y
}

// divergence describes how branch b differs, for the refusal.
func (r *Rekeyer) divergence(ctx context.Context, dir, b string) string {
	local, target := "refs/heads/"+b, targetRef+b
	msg := fmt.Sprintf("branch %s has diverged from the target", b)
	if out, err := r.Syncer.git(ctx, dir, "rev-list", "--left-right", "--count", local+"..."+target); err == nil {
		var ahead, behind int
		_, _ = fmt.Sscanf(out, "%d\t%d", &ahead, &behind)
		msg += fmt.Sprintf(": the clone has %d commit(s) the target lacks, the target has %d the clone lacks", ahead, behind)
	}
	for _, side := range []struct{ label, rng string }{{"only in the clone", target + ".." + local}, {"only in the target", local + ".." + target}} {
		if out, err := r.Syncer.git(ctx, dir, "log", "--oneline", "-n", "5", side.rng); err == nil && out != "" {
			msg += fmt.Sprintf("; %s: %s", side.label, strings.ReplaceAll(out, "\n", " | "))
		}
	}
	return msg + "; reconcile them in Forgejo or the clone first (Baton never forces)"
}

func (r *Rekeyer) archivePlan(ctx context.Context, f Forgejo, oldKey string) string {
	owner, name, _ := strings.Cut(oldKey, "/")
	if !strings.EqualFold(owner, r.CreateOwner) {
		return ""
	}
	manual := fmt.Sprintf("archive %s in Forgejo by hand (repo > Settings > Archive this repository); the bot is not an admin there", oldKey)
	info, err := f.GetRepo(ctx, owner, name)
	if err != nil {
		return manual
	}
	if info.Archived {
		return oldKey + " is archived already"
	}
	if !info.CanAdmin {
		return manual
	}
	return "will archive " + oldKey + " (the bot is admin there; reversible)"
}

func (r *Rekeyer) dropTargetRefs(ctx context.Context, dir string) {
	out, err := r.Syncer.git(ctx, dir, "for-each-ref", "--format=%(refname)", targetRef)
	if err != nil {
		return
	}
	for _, ref := range strings.Fields(out) {
		_, _ = r.Syncer.git(ctx, dir, "update-ref", "-d", ref)
	}
}

func (r *Rekeyer) perform(ctx context.Context, rep *RekeyReport, p projects.Project) error {
	s, dir := r.Syncer, p.Path
	if rep.Relation == RelPull {
		// The clone's main fast-forwards to the target's, under the BACKLOG.md lock.
		_, release, err := backlog.OpenStore(dir).Hold()
		if err != nil {
			return err
		}
		_, err = s.git(ctx, dir, "merge", "--ff-only", "--quiet", targetRef+rep.Base)
		release()
		if err != nil {
			return fmt.Errorf("fast-forward %s to %s: %w", rep.Base, rep.NewKey, err)
		}
	}
	args := []string{"push", "--atomic", "--quiet", "--", rep.NewURL}
	for _, b := range rep.Branches {
		args = append(args, "refs/heads/"+b+":refs/heads/"+b)
	}
	if _, err := s.git(ctx, dir, args...); err != nil {
		return fmt.Errorf("push to %s (nothing changed here; never forced): %w", rep.NewKey, err)
	}
	prev, err := s.git(ctx, dir, "remote", "get-url", Remote)
	if err != nil {
		return fmt.Errorf("read the %s remote: %w", Remote, err)
	}
	if _, err := s.git(ctx, dir, "remote", "set-url", Remote, rep.NewURL); err != nil {
		return fmt.Errorf("point %s at %s: %w", Remote, rep.NewKey, err)
	}
	if err := r.rekeyRows(p.ID, rep); err != nil {
		if _, rerr := s.git(ctx, dir, "remote", "set-url", Remote, prev); rerr != nil {
			return fmt.Errorf("record the rekey: %w (and the %s remote could not be put back to %s: %w)", err, Remote, prev, rerr)
		}
		return fmt.Errorf("record the rekey (the %s remote was put back): %w", Remote, err)
	}
	_ = events.Record(r.DB, "home", p.ID, fmt.Sprintf("%s rekeyed from %s to %s (baton home rekey)", p.Name, rep.OldKey, rep.NewKey))
	return nil
}

func (r *Rekeyer) rekeyRows(projectID string, rep *RekeyReport) error {
	tx, err := r.DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE project_keys SET key = ? WHERE key = ? AND project_id = ?`, []any{rep.NewKey, rep.OldKey, projectID}},
		{`UPDATE project_home SET forgejo_repo = ?, clone_url = ? WHERE project_id = ?`, []any{rep.NewKey, rep.NewURL, projectID}},
		{`UPDATE sat_commands SET project_key = ? WHERE project_key = ?`, []any{rep.NewKey, rep.OldKey}},
	} {
		if _, err := tx.Exec(q.sql, q.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}
